import 'dart:convert';
import 'dart:io';

import 'package:kubecenter/api/gitops_repository.dart';
import 'package:kubecenter/api/mesh_repository.dart';

typedef Json = Map<String, dynamic>;

Json _fixture(String field, Json Function(int) make) =>
    jsonDecode(jsonEncode({field: List.generate(1000, make)})) as Json;

typedef Decoder = List<Object> Function();

Map<String, Decoder> decoderFixtures() {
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
  return {
    'control': () => const <Object>[],
    'apps': () {
      final rows = AppListResponse.fromJson(apps).applications;
      if (rows.last.name != 'web-999' ||
          rows.first.source.targetRevision != 'main') {
        throw StateError('Application mismatch');
      }
      return rows;
    },
    'routes': () {
      final rows = RoutingResponse.fromJson(routes).routes;
      if (rows.last.destinations.single.host != 'web-999' ||
          rows.first.raw?['name'] != 'web-0') {
        throw StateError('Route mismatch');
      }
      return rows;
    },
  };
}

Json measureDecoder(String name, Decoder decode) {
  final times = <int>[];
  var checksum = 0;
  for (var i = -100; i < 300; i++) {
    final watch = Stopwatch()..start();
    checksum += decode().length;
    watch.stop();
    if (i >= 0) times.add(watch.elapsedMicroseconds);
  }

  if (checksum != (name == 'control' ? 0 : 400000)) {
    throw StateError('Wrong row count for $name');
  }
  times.sort();
  return {
    'profile': 'decoder-v1',
    'model': name,
    'checksum': checksum,
    'p50us': times[149],
    'p95us': times[284],
    'over16667us': times.where((t) => t > 16667).length,
    'rssBytes': ProcessInfo.currentRss,
    'peakRssBytes': ProcessInfo.maxRss,
  };
}
