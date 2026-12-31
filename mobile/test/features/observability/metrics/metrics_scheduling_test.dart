import 'dart:async';
import 'package:dio/dio.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:kubecenter/api/monitoring_repository.dart';
import 'package:kubecenter/cluster/cluster_provider.dart';
import 'package:kubecenter/features/observability/metrics/metrics_controller.dart';

class _Repo implements MonitoringRepository {
  final calls = <({String slug, CancelToken token, Completer<void> done})>[];
  @override
  Future<QueryRangeResult> queryRangeSlug({
    required String slug,
    required DateTime start,
    required DateTime end,
    required int stepSeconds,
    String? namespace,
    String? name,
    String? clusterIdOverride,
    CancelToken? cancelToken,
  }) async {
    expect(clusterIdOverride, 'a');
    final done = Completer<void>();
    calls.add((slug: slug, token: cancelToken!, done: done));
    await done.future;
    return const QueryRangeResult(
      resultType: 'matrix',
      series: [],
      warnings: [],
    );
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

void main() {
  const target = MetricsTarget(
    clusterId: 'a',
    kind: 'pods',
    namespace: 'default',
    name: 'web',
  );
  final provider = metricsControllerProvider(target);
  late _Repo repo;
  late ProviderContainer container;
  late ProviderSubscription<MetricsState> sub;

  setUp(() async {
    repo = _Repo();
    container = ProviderContainer(
      overrides: [monitoringRepositoryProvider.overrideWithValue(repo)],
    );
    addTearDown(container.dispose);
    container.read(activeClusterProvider.notifier).setCluster('a');
    sub = container.listen(provider, (_, next) {});
    sub.read();
    await pumpEventQueue();
    expect(repo.calls.map((r) => r.slug), ['pods/cpu', 'pods/memory']);
  });

  test('fast worker advances while the first chart is slow', () async {
    repo.calls[1].done.complete();
    await pumpEventQueue();
    expect(repo.calls[2].slug, 'pods/network-rx');
    expect(sub.read().panels.values.whereType<PanelLoaded>(), hasLength(1));
    repo.calls[2].done.complete();
    await pumpEventQueue();
    expect(repo.calls[3].slug, 'pods/network-tx');
    repo.calls[0].done.complete();
    repo.calls[3].done.complete();
    await pumpEventQueue();
    expect(sub.read().panels.values, everyElement(isA<PanelLoaded>()));
  });

  test('superseded workers never dequeue another panel', () async {
    final refresh = container.read(provider.notifier).refresh();
    expect(repo.calls, hasLength(4));
    for (final call in repo.calls.take(2)) {
      expect(call.token.isCancelled, isTrue);
      call.done.complete();
    }
    await pumpEventQueue();
    expect(repo.calls, hasLength(4));
    expect(sub.read().panels.values, everyElement(isA<PanelLoading>()));
    for (final call in repo.calls.skip(2)) {
      call.done.complete();
    }
    await pumpEventQueue();
    expect(repo.calls, hasLength(6));
    for (final call in repo.calls.skip(4)) {
      call.done.complete();
    }
    await refresh;
    expect(sub.read().panels.values, everyElement(isA<PanelLoaded>()));
  });

  test(
    'cluster switch stops queued HTTP and rejects old completions',
    () async {
      container.read(activeClusterProvider.notifier).setCluster('b');
      for (final call in repo.calls) {
        call.done.complete();
      }
      await pumpEventQueue();
      expect(repo.calls, hasLength(2));
      expect(sub.read().panels.values, everyElement(isA<PanelFailed>()));
    },
  );

  test('disposal cancels in-flight work and drops queued charts', () async {
    sub.close();
    await pumpEventQueue();
    for (final call in repo.calls) {
      expect(call.token.isCancelled, isTrue);
      call.done.complete();
    }
    await pumpEventQueue();
    expect(repo.calls, hasLength(2));
  });
}
