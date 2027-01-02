import 'dart:async';

import 'package:dio/dio.dart';
import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:kubecenter/api/dio_client.dart';
import 'package:kubecenter/auth/auth_repository.dart';
import 'package:kubecenter/auth/auth_state.dart';
import 'package:kubecenter/auth/secure_storage.dart';
import 'package:kubecenter/cluster/cluster_provider.dart';
import 'package:kubecenter/routing/app_router.dart';

import '../support/mock_dio_adapter.dart';

const _targets = '/api/v1/access/targets';
const _pods = '$_targets/east/namespaces/apps/pods';
const _generation = '2027-01-02T01:00:00Z';

Map<String, dynamic> _target({String id = 'east', String status = 'ready'}) => {
  'id': id,
  'generation': _generation,
  'revision': 4,
  'status': status,
  'namespaces': ['apps'],
};

class _Session {
  final mock = MockDioAdapter();
  final container = ProviderContainer(
    overrides: [
      backendUrlProvider.overrideWithValue('http://test'),
      secureTokenStoreProvider.overrideWithValue(InMemoryTokenStore()),
    ],
  );

  _Session() {
    addTearDown(container.dispose);
    container.read(dioProvider).httpClientAdapter = mock;
    container.read(refreshDioProvider).httpClientAdapter = mock;
    container.read(activeClusterProvider.notifier).setCluster('stale');
    mock.onJson(
      'GET',
      '/api/v1/auth/me',
      body: {
        'data': {
          'user': {'id': 'u1', 'username': 'alice', 'provider': 'oidc'},
          'managedAccess': true,
          'rbac': null,
        },
      },
    );
    mock.onJson(
      'GET',
      '$_targets/east/permissions',
      body: {
        'data': {
          ..._target(),
          'namespace': 'apps',
          'complete': true,
          'rules': [
            {
              'group': '',
              'resource': 'pods',
              'subresource': '',
              'verbs': ['list'],
            },
            {
              'group': 'wrong',
              'resource': 'services',
              'subresource': '',
              'verbs': ['list'],
            },
            {
              'group': 'apps',
              'resource': 'deployments',
              'subresource': 'scale',
              'verbs': ['list'],
            },
          ],
        },
      },
    );
    mock.onJson(
      'GET',
      _pods,
      body: {
        'data': {
          'items': [
            {
              'metadata': {'name': 'east-pod', 'namespace': 'apps'},
            },
          ],
        },
      },
    );
  }

  Future<void> pump(WidgetTester tester) async {
    await tester.runAsync(
      () => container
          .read(authRepositoryProvider.notifier)
          .applyAuthTokens(accessToken: 'test', refreshToken: 'refresh'),
    );
    final auth = container.read(authRepositoryProvider) as AuthAuthenticated;
    expect(auth.managedAccess, isTrue);
    await tester.pumpWidget(
      UncontrolledProviderScope(
        container: container,
        child: MaterialApp.router(
          routerConfig: container.read(appRouterProvider),
        ),
      ),
    );
    await tester.pumpAndSettle();
  }
}

Future<void> _select(WidgetTester tester) async {
  await tester.tap(find.text('east'));
  await tester.pumpAndSettle();
  await tester.tap(find.widgetWithText(ChoiceChip, 'apps'));
  await tester.pumpAndSettle();
}

void main() {
  testWidgets('account only with no assignments and no legacy routes', (
    tester,
  ) async {
    final s = _Session();
    s.mock.onJson('GET', _targets, body: {'data': <Object>[]});
    await s.pump(tester);
    s.container.read(appRouterProvider).go('/notifications');
    await tester.pumpAndSettle();
    expect(find.textContaining('No clusters assigned'), findsOneWidget);
    expect(find.byTooltip('Sign out'), findsOneWidget);
    expect(s.mock.requests.map((r) => r.path), ['/api/v1/auth/me', _targets]);
    for (final req in s.mock.requests) {
      expect(req.headers.containsKey('X-Cluster-ID'), isFalse);
      expect(req.headers.containsKey('X-Cluster-Generation'), isFalse);
    }
  });

  testWidgets('only reviewed namespace lists, revoke on revision change', (
    tester,
  ) async {
    final s = _Session();
    s.mock.onJson(
      'GET',
      _targets,
      body: {
        'data': [_target()],
      },
    );
    s.mock.onJson(
      'GET',
      _targets,
      body: {
        'data': [
          {..._target(), 'revision': 5},
        ],
      },
    );
    await s.pump(tester);
    expect(s.mock.requests, hasLength(2));
    await _select(tester);
    expect(find.text('east-pod'), findsOneWidget);
    expect(find.text('Services'), findsNothing);
    expect(find.text('Deployments'), findsNothing);
    for (final req in s.mock.requests.skip(2)) {
      expect(req.headers['X-Cluster-ID'], 'east');
      expect(req.headers['X-Cluster-Generation'], _generation);
    }
    expect(s.mock.requests[2].queryParameters, {'namespace': 'apps'});
    await tester.tap(find.byTooltip('Refresh'));
    await tester.pumpAndSettle();
    expect(find.textContaining('Access changed'), findsOneWidget);
    expect(find.text('east-pod'), findsNothing);
    expect(find.byType(ChoiceChip), findsNothing);
  });

  testWidgets('pending polls stop at outage without local fallback', (
    tester,
  ) async {
    final s = _Session();
    s.mock.onJson(
      'GET',
      _targets,
      body: {
        'data': [_target(status: 'pending')],
      },
    );
    s.mock.onJson(
      'GET',
      _targets,
      status: 503,
      body: {
        'error': {'message': 'down'},
      },
    );
    await s.pump(tester);
    expect(find.text('Access pending'), findsOneWidget);
    await tester.pump(const Duration(seconds: 11));
    await tester.pumpAndSettle();
    expect(find.textContaining('Could not verify'), findsOneWidget);
    expect(find.textContaining('No clusters assigned'), findsNothing);
    expect(find.text('local'), findsNothing);
  });

  testWidgets('renewal stays account only, no refresh or repeated discovery', (
    tester,
  ) async {
    final s = _Session();
    s.mock.onJson(
      'GET',
      _targets,
      status: 403,
      body: {
        'error': {'reason': 'membership_renewal_required', 'message': 'renew'},
      },
    );
    s.mock.onJson(
      'GET',
      '/api/v1/auth/providers',
      body: {
        'data': [
          {'id': 'corp', 'displayName': 'Work', 'type': 'oidc'},
        ],
      },
    );
    await s.pump(tester);
    await tester.pump(const Duration(minutes: 1));
    expect(find.text('Sign in with Work'), findsOneWidget);
    expect(find.text('alice'), findsOneWidget);
    expect(s.mock.requests.where((r) => r.path == _targets), hasLength(1));
    expect(s.mock.requests.where((r) => r.path.endsWith('/refresh')), isEmpty);
  });

  testWidgets('late workload read is canceled when changing target', (
    tester,
  ) async {
    final s = _Session();
    s.mock.onJson(
      'GET',
      _targets,
      body: {
        'data': [_target(), _target(id: 'west')],
      },
    );
    final pending = Completer<void>();
    CancelToken? token;
    s.container
        .read(dioProvider)
        .interceptors
        .add(
          InterceptorsWrapper(
            onResponse: (response, handler) async {
              if (response.requestOptions.path == _pods) {
                token = response.requestOptions.cancelToken;
                await pending.future;
              }
              handler.next(response);
            },
          ),
        );
    await s.pump(tester);
    await tester.tap(find.text('east'));
    await tester.pumpAndSettle();
    await tester.tap(find.widgetWithText(ChoiceChip, 'apps'));
    for (var i = 0; i < 10 && token == null; i++) {
      await tester.pump(const Duration(milliseconds: 50));
    }
    expect(token, isNotNull);
    await tester.tap(find.text('west'));
    await tester.pump();
    expect(token!.isCancelled, isTrue);
    pending.complete();
    await tester.pumpAndSettle();
    expect(find.text('east-pod'), findsNothing);
    expect(find.text('Pods'), findsNothing);
    await tester.pumpWidget(const SizedBox.shrink());
  });
}
