// Run through benchmark/run.dart so allocation counters are available.
import 'dart:async';
import 'dart:convert';
import 'dart:developer';
import 'dart:io';
import 'dart:isolate';

import 'package:flutter_test/flutter_test.dart';
import 'package:kubecenter/api/gitops_repository.dart';
import 'package:kubecenter/api/mesh_repository.dart';

typedef Json = Map<String, dynamic>;

Json _fixture(String field, Json Function(int) make) =>
    jsonDecode(jsonEncode({field: List.generate(1000, make)})) as Json;

void main() {
  test('decoder-v1', () async {
    final uri = (await Service.getInfo()).serverWebSocketUri;
    if (uri == null) {
      throw StateError(
        'Run dart benchmark/run.dart with the VM service enabled',
      );
    }
    final vm = await WebSocket.connect(uri.toString());
    final input = StreamIterator<dynamic>(vm);
    addTearDown(() async {
      await input.cancel();
      await vm.close();
    });
    final id = Service.getIsolateId(Isolate.current)!;

    Future<String> snapshot({required bool reset}) async {
      vm.add(
        jsonEncode({
          'jsonrpc': '2.0',
          'id': 1,
          'method': 'getAllocationProfile',
          'params': {
            'isolateId': id,
            if (reset) 'gc': true,
            if (reset) 'reset': true,
          },
        }),
      );
      if (!await input.moveNext()) {
        throw StateError('Missing allocation profile');
      }
      return input.current as String;
    }

    // Parse both responses after the measurement. Report selected classes
    // separately so VM service overhead can be seen in the control.
    Map<String, int> counts(String raw) {
      final result = (jsonDecode(raw) as Json)['result'] as Json;
      final members = (result['members'] as List<dynamic>).cast<Json>();
      const tracked = {
        '_Map',
        '_List',
        '_GrowableList',
        'NormalizedApp',
        'TrafficRoute',
        'AppSource',
        'RouteDestination',
        'RouteMatcher',
      };
      final totals = <String, int>{};
      for (final member in members) {
        final name = (member['class'] as Json)['name'] as String;
        if (tracked.contains(name)) {
          totals[name] =
              (totals[name] ?? 0) + (member['instancesAccumulated'] as int);
        }
      }
      return totals;
    }

    Future<void> measure(String name, List<Object> Function() decode) async {
      final times = <int>[];
      var checksum = 0;
      for (var i = -100; i < 300; i++) {
        final watch = Stopwatch()..start();
        checksum += decode().length;
        watch.stop();
        if (i >= 0) times.add(watch.elapsedMicroseconds);
      }
      expect(checksum, name == 'control' ? 0 : 400000);
      times.sort();
      final before = await snapshot(reset: true);
      // Keep one full response alive across the snapshot. A collection
      // between repeated decodes can discard earlier object counts.
      final response = decode();
      final after = await snapshot(reset: false);
      expect(response, hasLength(name == 'control' ? 0 : 1000));
      final start = counts(before);
      final end = counts(after);
      if (name != 'control') {
        final model = name == 'apps' ? 'NormalizedApp' : 'TrafficRoute';
        expect(end[model]! - (start[model] ?? 0), 1000);
      }
      stdout.writeln(
        jsonEncode({
          'profile': 'decoder-v1',
          'model': name,
          'checksum': checksum,
          'p50us': times[149],
          'p95us': times[284],
          'over16667us': times.where((t) => t > 16667).length,
          'allocationsPerDecode': {
            for (final e in end.entries) e.key: e.value - (start[e.key] ?? 0),
          },
        }),
      );
    }

    final apps = _fixture(
      'applications',
      (i) => {
        'name': 'web-$i',
        'namespace': 'shop',
        'tool': 'argocd',
        'kind': 'Application',
        'id': 'argocd:shop:web-$i',
        'healthStatus': 'Healthy',
        'syncStatus': 'Synced',
        'source': {
          'repoURL': 'https://example.org/repo',
          'path': 'apps/web',
          'targetRevision': 'main',
        },
      },
    );
    final routes = _fixture(
      'routes',
      (i) => {
        'name': 'web-$i',
        'namespace': 'shop',
        'mesh': 'istio',
        'kind': 'VirtualService',
        'id': 'istio:shop:vs:web-$i',
        'hosts': ['web-$i'],
        'matchers': [
          {'pathPrefix': '/v1'},
        ],
        'destinations': [
          {'host': 'web-$i', 'weight': 100},
        ],
        'raw': {'name': 'web-$i'},
      },
    );
    await measure('control', () => const <Object>[]);
    await measure('apps', () {
      final rows = AppListResponse.fromJson(apps).applications;
      if (rows.last.name != 'web-999' ||
          rows.first.source.targetRevision != 'main') {
        throw StateError('Application mismatch');
      }
      return rows;
    });
    await measure('routes', () {
      final rows = RoutingResponse.fromJson(routes).routes;
      if (rows.last.destinations.single.host != 'web-999' ||
          rows.first.raw?['name'] != 'web-0') {
        throw StateError('Route mismatch');
      }
      return rows;
    });
  });
}
