// Tests for GitOpsRepository: endpoint paths, X-Cluster-ID header
// threading, wire-type parsing, status-on-5xx fallback, composite-ID
// URL encoding round-trip.

import 'dart:collection';
import 'dart:convert';
import 'dart:typed_data';

import 'package:dio/dio.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:kubecenter/api/api_error.dart';
import 'package:kubecenter/api/dio_client.dart';
import 'package:kubecenter/api/gitops_repository.dart';
import 'package:kubecenter/auth/secure_storage.dart';

import '../support/mock_dio_adapter.dart';

ResponseBody _json(Object body, {int status = 200}) {
  return ResponseBody.fromBytes(
    Uint8List.fromList(utf8.encode(jsonEncode(body))),
    status,
    headers: {
      Headers.contentTypeHeader: ['application/json'],
    },
  );
}

({ProviderContainer container, MockDioAdapter mock}) _make() {
  final mock = MockDioAdapter();
  final container = ProviderContainer(
    overrides: [
      backendUrlProvider.overrideWithValue('http://test'),
      secureTokenStoreProvider.overrideWithValue(InMemoryTokenStore()),
    ],
  );
  container.read(refreshDioProvider).httpClientAdapter = mock;
  container.read(dioProvider).httpClientAdapter = mock;
  return (container: container, mock: mock);
}

void main() {
  test('app lists accept mixed map types and snapshot source fields', () {
    final source = <String, dynamic>{'path': 'apps/api'};
    final app = <String, dynamic>{'name': 'api', 'source': source};
    final input = [app, null, <dynamic, dynamic>{'name': 'web'}];
    final result = AppListResponse.fromJson({'applications': input});
    app['name'] = 'changed';
    source['path'] = 'changed';
    input.clear();
    expect(result.applications.map((a) => a.name), ['api', 'web']);
    expect(result.applications.first.source.path, 'apps/api');
  });

  test('app lists still reject non-string keys and wrong field types', () {
    for (final app in [
      <dynamic, dynamic>{'name': 'api', 1: 'bad'},
      <String, dynamic>{'source': <dynamic, dynamic>{1: 'bad'}},
      <String, dynamic>{'name': 45},
    ]) {
      expect(
        () => AppListResponse.fromJson({'applications': [app]}),
        throwsA(isA<TypeError>()),
      );
    }
  });

  test('app and source fields use JSON key equality for custom maps', () {
    final source = LinkedHashMap<String, dynamic>(
      equals: (a, b) => a.toLowerCase() == b.toLowerCase(),
      hashCode: (key) => key.toLowerCase().hashCode,
    )..['PATH'] = 'wrong case';
    final app = LinkedHashMap<String, dynamic>.identity()
      ..[String.fromCharCodes('name'.codeUnits)] = 'api'
      ..['source'] = source;
    final result = AppListResponse.fromJson({
      'applications': [app],
    }).applications.single;
    expect(result.name, 'api');
    expect(result.source.path, isNull);
  });

  group('GitOpsRepository.status', () {
    test('parses argocd-only detection with appSetsAvailable', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson(
        'GET',
        '/api/v1/gitops/status',
        body: {
          'data': {
            'detected': 'argocd',
            'argocd': {
              'available': true,
              'namespace': 'argocd',
              'appSetsAvailable': true,
            },
            'fluxcd': {'available': false},
            'lastChecked': '2026-05-12T10:00:00Z',
          },
        },
      );

      final s = await container.read(gitOpsRepositoryProvider).status();
      expect(s.isInstalled, isTrue);
      expect(s.hasArgo, isTrue);
      expect(s.hasFlux, isFalse);
      expect(s.argoCD.available, isTrue);
      expect(s.argoCD.appSetsAvailable, isTrue);
      expect(s.fluxCD.available, isFalse);
      expect(s.lastChecked, '2026-05-12T10:00:00Z');
    });

    test('parses both engines detected', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson(
        'GET',
        '/api/v1/gitops/status',
        body: {
          'data': {
            'detected': 'both',
            'argocd': {'available': true, 'appSetsAvailable': false},
            'fluxcd': {
              'available': true,
              'controllers': ['source', 'kustomize', 'helm'],
            },
          },
        },
      );

      final s = await container.read(gitOpsRepositoryProvider).status();
      expect(s.detected, 'both');
      expect(s.hasArgo, isTrue);
      expect(s.hasFlux, isTrue);
      expect(s.argoCD.appSetsAvailable, isFalse);
      expect(s.fluxCD.controllers, ['source', 'kustomize', 'helm']);
    });

    test('503 from status endpoint returns GitOpsStatus.empty', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.on(
        'GET',
        '/api/v1/gitops/status',
        (_) => _json({
          'error': {'code': 503, 'message': 'gitops not configured'},
        }, status: 503),
      );

      final s = await container.read(gitOpsRepositoryProvider).status();
      expect(s.isInstalled, isFalse);
      expect(s.detected, '');
    });

    test('parses reason when present, null when absent or empty', () async {
      expect(
        GitOpsStatus.fromJson({'detected': '', 'reason': 'unreachable'}).reason,
        'unreachable',
      );
      expect(GitOpsStatus.fromJson({'detected': ''}).reason, isNull);
      expect(
        GitOpsStatus.fromJson({'detected': '', 'reason': ''}).reason,
        isNull,
      );
      expect(GitOpsStatus.empty.reason, isNull);
    });

    test('5xx carrying an R-8 reason is rethrown, not swallowed', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.on(
        'GET',
        '/api/v1/gitops/status',
        (_) => _json({
          'error': {
            'code': 502,
            'message': 'cluster down',
            'reason': 'unreachable',
          },
        }, status: 502),
      );

      await expectLater(
        container.read(gitOpsRepositoryProvider).status(),
        throwsA(isA<ApiError>().having((e) => e.reason, 'reason', 'unreachable')),
      );
    });

    test('forwards X-Cluster-ID when overridden', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson(
        'GET',
        '/api/v1/gitops/status',
        body: {
          'data': {'detected': ''},
        },
      );

      await container
          .read(gitOpsRepositoryProvider)
          .status(clusterIdOverride: 'staging-east');

      expect(mock.requests, hasLength(1));
      expect(mock.requests.single.headers['X-Cluster-ID'], 'staging-east');
    });
  });

  group('GitOpsRepository.listApplications', () {
    test('parses normalized apps + summary', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson(
        'GET',
        '/api/v1/gitops/applications',
        body: {
          'data': {
            'applications': [
              {
                'id': 'argo:argocd:my-app',
                'name': 'my-app',
                'namespace': 'argocd',
                'tool': 'argocd',
                'kind': 'Application',
                'syncStatus': 'synced',
                'healthStatus': 'healthy',
                'source': {
                  'repoURL': 'https://github.com/me/repo',
                  'path': 'apps/web',
                  'targetRevision': 'main',
                },
                'managedResourceCount': 7,
              },
              {
                'id': 'flux-hr:flux-system:my-release',
                'name': 'my-release',
                'namespace': 'flux-system',
                'tool': 'fluxcd',
                'kind': 'HelmRelease',
                'syncStatus': 'outofsync',
                'healthStatus': 'degraded',
                'source': {'chartName': 'redis', 'chartVersion': '17.4.0'},
                'managedResourceCount': 0,
                'suspended': true,
              },
            ],
            'summary': {
              'total': 2,
              'synced': 1,
              'outOfSync': 1,
              'degraded': 1,
              'progressing': 0,
              'suspended': 1,
            },
          },
        },
      );

      final res =
          await container.read(gitOpsRepositoryProvider).listApplications();
      expect(res.applications, hasLength(2));
      expect(res.applications.first.id, 'argo:argocd:my-app');
      expect(res.applications.first.source.path, 'apps/web');
      expect(res.applications.last.suspended, isTrue);
      expect(res.summary.synced, 1);
      expect(res.summary.outOfSync, 1);
    });

    test('surfaces 5xx as ApiError', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.on(
        'GET',
        '/api/v1/gitops/applications',
        (_) => _json({
          'error': {'code': 500, 'message': 'internal error'},
        }, status: 500),
      );

      await expectLater(
        container.read(gitOpsRepositoryProvider).listApplications(),
        throwsA(isA<ApiError>()),
      );
    });
  });

  group('GitOpsRepository.getApplication', () {
    test('URL-encodes composite id on the wire (single encode)', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      // Backend's parseCompositeID does ONE URL-decode of the segment
      // before splitting on ':'. So Uri.encodeComponent("argo:argocd:my-app")
      // = "argo%3Aargocd%3Amy-app" is what the wire path must contain.
      mock.onJson(
        'GET',
        '/api/v1/gitops/applications/argo%3Aargocd%3Amy-app',
        body: {
          'data': {
            'app': {
              'id': 'argo:argocd:my-app',
              'name': 'my-app',
              'namespace': 'argocd',
              'tool': 'argocd',
              'kind': 'Application',
              'syncStatus': 'synced',
              'healthStatus': 'healthy',
              'source': {'repoURL': 'https://github.com/me/repo'},
            },
            'resources': [
              {
                'kind': 'Deployment',
                'namespace': 'default',
                'name': 'web',
                'status': 'Synced',
                'health': 'Healthy',
              },
            ],
            'history': [
              {
                'revision': 'abcdef1234567890',
                'status': 'Synced',
                'message': 'bump web image',
                'deployedAt': '2026-05-11T12:00:00Z',
              },
            ],
          },
        },
      );

      final detail = await container
          .read(gitOpsRepositoryProvider)
          .getApplication(id: 'argo:argocd:my-app');
      expect(detail.app.name, 'my-app');
      expect(detail.resources, hasLength(1));
      expect(detail.history, hasLength(1));
      expect(detail.history!.single.revision, 'abcdef1234567890');
    });

    test('HelmRelease detail with omitted resources + history', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson(
        'GET',
        '/api/v1/gitops/applications/flux-hr%3Aflux-system%3Amy-release',
        body: {
          'data': {
            'app': {
              'id': 'flux-hr:flux-system:my-release',
              'name': 'my-release',
              'namespace': 'flux-system',
              'tool': 'fluxcd',
              'kind': 'HelmRelease',
              'syncStatus': 'synced',
              'healthStatus': 'healthy',
              'source': {'chartName': 'redis'},
            },
            // resources + history intentionally omitted (Flux HelmRelease).
          },
        },
      );

      final detail = await container
          .read(gitOpsRepositoryProvider)
          .getApplication(id: 'flux-hr:flux-system:my-release');
      expect(detail.app.hidesResourcesAndHistory, isTrue);
      // Null is the signal the tab should be hidden — "empty list"
      // would mean "tab visible, no rows".
      expect(detail.resources, isNull);
      expect(detail.history, isNull);
    });
  });

  group('GitOpsRepository.status 4xx rethrow', () {
    test('401 from status endpoint surfaces as ApiError', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.on(
        'GET',
        '/api/v1/gitops/status',
        (_) => _json({
          'error': {'code': 401, 'message': 'unauthorized'},
        }, status: 401),
      );

      await expectLater(
        container.read(gitOpsRepositoryProvider).status(),
        throwsA(isA<ApiError>()),
      );
    });
  });

  group('GitOpsRepository.listApplicationSets', () {
    test('parses normalized appsets from camelCase envelope key', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      // The handler emits `applicationSets` (camelCase) in the JSON.
      // The lowercase form is only the URL segment.
      mock.onJson(
        'GET',
        '/api/v1/gitops/applicationsets',
        body: {
          'data': {
            'applicationSets': [
              {
                'id': 'argo-as:argocd:my-set',
                'name': 'my-set',
                'namespace': 'argocd',
                'tool': 'argocd',
                'generatorTypes': ['list'],
                'templateSource': {'repoURL': 'https://github.com/me/repo'},
                'templateDestination': 'in-cluster/default',
                'status': 'Healthy',
                'generatedAppCount': 3,
                'preserveOnDeletion': false,
                'createdAt': '2026-05-01T00:00:00Z',
              },
            ],
            'total': 1,
          },
        },
      );

      final sets = await container
          .read(gitOpsRepositoryProvider)
          .listApplicationSets();
      expect(sets, hasLength(1));
      expect(sets.single.id, 'argo-as:argocd:my-set');
      expect(sets.single.generatorTypes, ['list']);
      expect(sets.single.generatedAppCount, 3);
    });

    test('empty when envelope is missing the camelCase key', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson(
        'GET',
        '/api/v1/gitops/applicationsets',
        body: {
          'data': {'total': 0},
        },
      );

      final sets = await container
          .read(gitOpsRepositoryProvider)
          .listApplicationSets();
      expect(sets, isEmpty);
    });
  });

  group('GitOpsRepository.listApplicationSets errors', () {
    test('5xx surfaces as ApiError', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.on(
        'GET',
        '/api/v1/gitops/applicationsets',
        (_) => _json({
          'error': {'code': 503, 'message': 'service unavailable'},
        }, status: 503),
      );

      await expectLater(
        container.read(gitOpsRepositoryProvider).listApplicationSets(),
        throwsA(isA<ApiError>()),
      );
    });
  });

  group('GitOpsRepository.getApplicationSet', () {
    test('parses appset + generators + conditions + applications',
        () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson(
        'GET',
        '/api/v1/gitops/applicationsets/argo-as%3Aargocd%3Amy-set',
        body: {
          'data': {
            'appSet': {
              'id': 'argo-as:argocd:my-set',
              'name': 'my-set',
              'namespace': 'argocd',
              'tool': 'argocd',
              'generatorTypes': ['git'],
              'templateSource': {'repoURL': 'https://example.com/r'},
              'templateDestination': 'in-cluster/default',
              'status': 'Healthy',
            },
            'generators': [
              {
                'git': {
                  'repoURL': 'https://example.com/r',
                  'revision': 'HEAD',
                },
              },
            ],
            'conditions': [
              {
                'type': 'ErrorOccurred',
                'status': 'False',
                'reason': 'NoErrors',
              },
            ],
            'applications': [
              {
                'id': 'argo:argocd:child-app',
                'name': 'child-app',
                'namespace': 'argocd',
                'tool': 'argocd',
                'kind': 'Application',
                'syncStatus': 'synced',
                'healthStatus': 'healthy',
                'source': {'repoURL': 'https://example.com/r'},
              },
            ],
          },
        },
      );

      final detail = await container
          .read(gitOpsRepositoryProvider)
          .getApplicationSet(id: 'argo-as:argocd:my-set');
      expect(detail.appSet.name, 'my-set');
      expect(detail.generators, hasLength(1));
      expect(detail.generators.single.containsKey('git'), isTrue);
      expect(detail.conditions, hasLength(1));
      expect(detail.conditions.single.isError, isFalse);
      expect(detail.applications, hasLength(1));
      expect(detail.applications.single.id, 'argo:argocd:child-app');
    });

    test('5xx response surfaces as ApiError', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.on(
        'GET',
        '/api/v1/gitops/applicationsets/argo-as%3Aargocd%3Amy-set',
        (_) => _json({
          'error': {'code': 500, 'message': 'internal error'},
        }, status: 500),
      );

      await expectLater(
        container
            .read(gitOpsRepositoryProvider)
            .getApplicationSet(id: 'argo-as:argocd:my-set'),
        throwsA(isA<ApiError>()),
      );
    });
  });

  group('AppSetCondition.isError', () {
    test('true when status is True and type contains error', () {
      const c = AppSetCondition(
        type: 'ErrorOccurred',
        status: 'True',
        message: 'git repo not found',
        reason: 'GitRepoNotFound',
      );
      expect(c.isError, isTrue);
    });

    test('false when status is False even if type contains error', () {
      const c = AppSetCondition(
        type: 'ErrorOccurred',
        status: 'False',
        reason: 'NoErrors',
      );
      expect(c.isError, isFalse);
    });

    test('false when type does not contain error', () {
      const c = AppSetCondition(
        type: 'ResourcesUpToDate',
        status: 'True',
      );
      expect(c.isError, isFalse);
    });
  });

  group('NormalizedApp.hidesResourcesAndHistory', () {
    test('only true for flux-hr prefix', () {
      const argo = NormalizedApp(
        id: 'argo:argocd:my-app',
        name: 'my-app',
        namespace: 'argocd',
        tool: 'argocd',
        kind: 'Application',
        syncStatus: 'synced',
        healthStatus: 'healthy',
        source: AppSource(),
      );
      const fluxKs = NormalizedApp(
        id: 'flux-ks:flux-system:my-ks',
        name: 'my-ks',
        namespace: 'flux-system',
        tool: 'fluxcd',
        kind: 'Kustomization',
        syncStatus: 'synced',
        healthStatus: 'healthy',
        source: AppSource(),
      );
      const fluxHr = NormalizedApp(
        id: 'flux-hr:flux-system:my-release',
        name: 'my-release',
        namespace: 'flux-system',
        tool: 'fluxcd',
        kind: 'HelmRelease',
        syncStatus: 'synced',
        healthStatus: 'healthy',
        source: AppSource(),
      );
      expect(argo.hidesResourcesAndHistory, isFalse);
      expect(fluxKs.hidesResourcesAndHistory, isFalse);
      expect(fluxHr.hidesResourcesAndHistory, isTrue);
    });
  });

  // ---------------------------------------------------------------------
  // PR-4j: async commit enrichment (deferred from PR-4e)
  // ---------------------------------------------------------------------

  // #20 — GitCommitEnrichmentKey ordering invariance.
  group('GitCommitEnrichmentKey ordering invariance', () {
    test('two keys with shas in different order are equal', () {
      final a = GitCommitEnrichmentKey(
        clusterId: 'local',
        repoURL: 'https://github.com/org/repo',
        shas: ['abc1234abc1234abc1234abc1234abc1234abc12',
               'def5678def5678def5678def5678def5678def56'],
      );
      final b = GitCommitEnrichmentKey(
        clusterId: 'local',
        repoURL: 'https://github.com/org/repo',
        shas: ['def5678def5678def5678def5678def5678def56',
               'abc1234abc1234abc1234abc1234abc1234abc12'],
      );
      expect(a, equals(b),
          reason:
              'shaKey is sorted so insertion-order differences do not '
              'produce different cache slots.');
      expect(a.hashCode, equals(b.hashCode));
      // shas getter preserves insertion order of the first key.
      expect(a.shas.first, 'abc1234abc1234abc1234abc1234abc1234abc12',
          reason:
              'shas preserves insertion order while shaKey is sorted.');
    });
  });

  // #21 — getCommits 200 with missing commits key → empty map.
  group('GitOpsRepository.getCommits missing commits key', () {
    test('200 with no commits field returns empty map', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson('GET', '/api/v1/gitops/commits', body: {
        'data': {'errors': <String, Object?>{}},
      });

      final out = await container
          .read(gitOpsRepositoryProvider)
          .getCommits(
            repoURL: 'https://github.com/org/repo',
            shas: ['abc1234abc1234abc1234abc1234abc1234abc12'],
          );
      expect(out, isEmpty,
          reason:
              '200 with no commits key (GitHub provider not configured) '
              'must return an empty map, not throw.');
    });
  });

  // #22 — GitCommitEnrichmentKey >50 SHA cap.
  group('GitCommitEnrichmentKey 50-SHA cap', () {
    test('60 unique SHAs are capped to 50, dropping entries 51-60', () {
      final shas = List.generate(
        60,
        (i) => i.toString().padLeft(2, '0') * 20,
      );
      // Ensure all generated values are exactly 40 chars.
      final validShas = shas
          .map((s) => s.substring(0, 40))
          .toList();

      final key = GitCommitEnrichmentKey(
        clusterId: 'local',
        repoURL: 'https://example.com',
        shas: validShas,
      );
      expect(key.shas.length, 50,
          reason: 'Backend caps at 50; key must mirror this.');
      // After fix #10 the dropped entries are the last insertion-order
      // ones (indices 50-59), not the alphabetically-last.
      expect(key.shas.first, validShas.first,
          reason: 'First inserted SHA must be first in shas.');
      expect(key.shas.last, validShas[49],
          reason: 'Entries 51-60 must be dropped, not alphabetical tail.');
    });
  });

  group('GitOpsRepository.getCommits (PR-4j)', () {
    test('parses sha → commit metadata map', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson('GET', '/api/v1/gitops/commits', body: {
        'data': {
          'commits': {
            // Real backend keys by the full SHA the request supplied,
            // not by an abbreviated form.
            'abc1234abc1234abc1234abc1234abc1234abc12': {
              'sha': 'abc1234abc1234abc1234abc1234abc1234abc12',
              'title': 'Bump nginx to 1.25.3',
              'message': 'Bump nginx to 1.25.3\n\nCloses #42',
              'authorName': 'Operator',
              'authorDate': '2026-05-10T09:30:00Z',
              'webUrl': 'https://github.com/org/repo/commit/abc1234',
            },
          },
          'unavailable': <String>[],
        },
      });

      final out = await container
          .read(gitOpsRepositoryProvider)
          .getCommits(
            repoURL: 'https://github.com/org/repo',
            shas: ['abc1234abc1234abc1234abc1234abc1234abc12'],
          );
      expect(out, hasLength(1));
      expect(
          out['abc1234abc1234abc1234abc1234abc1234abc12']?.title,
          'Bump nginx to 1.25.3');
      expect(
          out['abc1234abc1234abc1234abc1234abc1234abc12']?.authorName,
          'Operator');
    });

    test('empty repoURL or shas skips the network call entirely', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      final out = await container
          .read(gitOpsRepositoryProvider)
          .getCommits(repoURL: '', shas: ['abc']);
      expect(out, isEmpty);
      expect(mock.requests, isEmpty,
          reason:
              'Skipping the call when inputs are empty avoids triggering '
              'the backend 400-on-missing-params path.');
    });

    test('403 (RBAC) collapses to empty map (best-effort)', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson('GET', '/api/v1/gitops/commits', status: 403, body: {
        'error': {
          'code': 403,
          'message': 'no visible application uses this repository',
        },
      });

      final out = await container
          .read(gitOpsRepositoryProvider)
          .getCommits(
            repoURL: 'https://github.com/private/repo',
            shas: ['abc1234abc1234abc1234abc1234abc1234abc12'],
          );
      expect(out, isEmpty,
          reason:
              'Commit enrichment is informational; any non-cancel error '
              'must degrade to an empty map so the History tab keeps '
              'rendering without commit subjects.');
    });

    test('5xx collapses to empty map', () async {
      final (:container, :mock) = _make();
      addTearDown(container.dispose);

      mock.onJson('GET', '/api/v1/gitops/commits', status: 503, body: {
        'error': {'code': 503, 'message': 'github offline'},
      });

      final out = await container
          .read(gitOpsRepositoryProvider)
          .getCommits(
            repoURL: 'https://github.com/org/repo',
            shas: ['abc1234abc1234abc1234abc1234abc1234abc12'],
          );
      expect(out, isEmpty);
    });

    test('GitCommitEnrichmentKey canonicalises SHA list', () async {
      // Order-independent + case-folded so the cache slot doesn't
      // proliferate on identical input.
      final a = GitCommitEnrichmentKey(
        clusterId: 'local',
        repoURL: 'https://github.com/org/repo',
        shas: ['ABC', 'def', 'abc'],
      );
      final b = GitCommitEnrichmentKey(
        clusterId: 'local',
        repoURL: 'https://github.com/org/repo',
        shas: ['def', 'abc'],
      );
      expect(a, equals(b),
          reason: 'Duplicate + case-folded + sorted SHAs collapse.');
    });
  });
}
