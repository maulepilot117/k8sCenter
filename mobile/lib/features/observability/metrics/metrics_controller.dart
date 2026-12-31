// Controller behind the Metrics tab. Owns the time range, fires one
// `query_range` per panel, and surfaces per-panel state so the chart
// grid can render partial success (one panel 502s, others render).
//
// Race protection comes from the `RefreshableController` mixin:
//   * supersede() rotates the CancelToken + bumps the dispatch id on
//     every time-range change so an in-flight 7d fetch can't write
//     over a fresh 1h selection.
//   * Cluster pin is re-checked at result arrival (postEmission). The
//     wire request itself was already pinned via `X-Cluster-ID`, so a
//     post-emission mismatch surfaces the "request landed on pinned
//     cluster" copy rather than silently writing a different cluster's
//     metrics under the active cluster's screen.
//   * isDisposed gates every post-await state write.
//
// The controller is keyed on the full target (cluster + kind + ns +
// name) so navigating between two pod detail screens doesn't reuse
// the previous pod's series under the new screen — Riverpod's
// autoDispose family handles the cache slot, the controller just
// has to honor the key.

import 'dart:async';

import 'package:dio/dio.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../../api/api_error.dart';
import '../../../api/monitoring_repository.dart';
import '../../../cluster/cluster_provider.dart';
import '../../../widgets/refreshable_controller.dart';
import 'metric_panels.dart';

/// Composite key for the metrics controller family. Mirrors
/// `ResourceGetKey` shape; carries `clusterId` so cluster swaps don't
/// reuse the prior cluster's slot.
class MetricsTarget {
  const MetricsTarget({
    required this.clusterId,
    required this.kind,
    required this.namespace,
    required this.name,
  });

  final String clusterId;

  /// Backend-canonical plural kind (e.g. "pods", "persistentvolumeclaims").
  final String kind;

  /// Empty for cluster-scoped kinds like "nodes".
  final String namespace;

  final String name;

  @override
  bool operator ==(Object other) =>
      other is MetricsTarget &&
      other.clusterId == clusterId &&
      other.kind == kind &&
      other.namespace == namespace &&
      other.name == name;

  @override
  int get hashCode => Object.hash(clusterId, kind, namespace, name);
}

/// Mirror of the user-facing TimePreset to keep the controller free of
/// widget imports. The tab translates the picker's enum into this one.
enum MetricsPreset { last15m, last1h, last6h, last24h, last7d, custom }

/// Initial time window picked when the tab first mounts. 1h matches
/// the web's `PromQLQuery.tsx` default and covers the median oncall
/// "is this thing in trouble right now" sweep.
({DateTime start, DateTime end, MetricsPreset preset}) _defaultRange() {
  final end = DateTime.now();
  return (
    start: end.subtract(const Duration(hours: 1)),
    end: end,
    preset: MetricsPreset.last1h,
  );
}

/// Snapshot of one panel's fetch status.
sealed class PanelStatus {
  const PanelStatus();
}

class PanelLoading extends PanelStatus {
  const PanelLoading();
}

class PanelLoaded extends PanelStatus {
  const PanelLoaded(this.result);
  final QueryRangeResult result;
}

class PanelFailed extends PanelStatus {
  const PanelFailed(this.message);
  final String message;
}

/// State the Metrics tab consumes. `cancelled` flips while a refresh
/// is in flight so the picker can disable presets until the
/// supersession resolves (without it, a fast-tapping operator can
/// queue six concurrent fetches that all land in the wrong order).
class MetricsState {
  const MetricsState({required this.range, required this.panels});

  final ({DateTime start, DateTime end, MetricsPreset preset}) range;
  final Map<String, PanelStatus> panels;

  MetricsState copyWith({
    ({DateTime start, DateTime end, MetricsPreset preset})? range,
    Map<String, PanelStatus>? panels,
  }) {
    return MetricsState(
      range: range ?? this.range,
      panels: panels ?? this.panels,
    );
  }
}

class MetricsController
    extends AutoDisposeFamilyNotifier<MetricsState, MetricsTarget>
    with RefreshableController {
  late MetricsTarget _target;

  @override
  String get pinnedClusterId => _target.clusterId;

  @override
  String currentActiveClusterId(Ref ref) => ref.read(activeClusterProvider);

  @override
  MetricsState build(MetricsTarget arg) {
    _target = arg;
    initRefreshable(ref);
    final initialRange = _defaultRange();
    final panels = metricPanelsByKind[arg.kind] ?? const <MetricPanel>[];
    final initialStatuses = <String, PanelStatus>{
      for (final p in panels) p.id: const PanelLoading(),
    };
    // Schedule the fetch via microtask so Riverpod has committed the
    // initial state before panel completions read it back. Without this
    // yield, the first await in `_fetchAll` can land before `state` is
    // observable, and the per-panel writes silently drop.
    //
    // Capture the dispatch id eagerly so a same-tick `setRange()` or
    // `refresh()` call (which bumps `_dispatchId` via `supersede`)
    // invalidates this build's fetch before it launches — without
    // this guard, the initial 1h range fetch could still produce the
    // winning result for a user-selected 24h range.
    final captured = captureDispatchId();
    scheduleMicrotask(() {
      if (isDisposed || !isFresh(captured)) return;
      unawaited(_fetchAll(panels, initialRange, capturedOverride: captured));
    });
    return MetricsState(range: initialRange, panels: initialStatuses);
  }

  /// Operator picked a new time range. Cancels every in-flight panel
  /// fetch via `supersede()` and re-fires with the new range.
  void setRange(DateTime start, DateTime end, MetricsPreset preset) {
    if (isDisposed) return;
    final next = (start: start, end: end, preset: preset);
    final panels = metricPanelsByKind[_target.kind] ?? const <MetricPanel>[];
    state = MetricsState(
      range: next,
      panels: {for (final p in panels) p.id: const PanelLoading()},
    );
    supersede('time-range changed');
    unawaited(_fetchAll(panels, next));
  }

  /// Re-fires every panel with the current range. Used by pull-to-
  /// refresh and the error-card retry button.
  Future<void> refresh() async {
    if (isDisposed) return;
    final range = state.range;
    final panels = metricPanelsByKind[_target.kind] ?? const <MetricPanel>[];
    state = MetricsState(
      range: range,
      panels: {for (final p in panels) p.id: const PanelLoading()},
    );
    supersede('manual refresh');
    await _fetchAll(panels, range);
  }

  Future<void> _fetchAll(
    List<MetricPanel> panels,
    ({DateTime start, DateTime end, MetricsPreset preset}) range, {
    int? capturedOverride,
  }) async {
    if (panels.isEmpty) return;
    final captured = capturedOverride ?? captureDispatchId();
    final repo = ref.read(monitoringRepositoryProvider);
    final rangeSec = range.end
        .difference(range.start)
        .inSeconds
        .clamp(1, 365 * 24 * 3600);
    final step = MonitoringRepository.computeStep(rangeSec);

    // F#4 — slug endpoint accepts only `namespace` + `name` params; the
    // backend re-derives the PromQL from the slug. Cluster-scoped kinds
    // (nodes, pvs, storageclasses, validatingwebhookconfigurations,
    // mutatingwebhookconfigurations) send `name` only. namespaces/* slugs
    // put the namespace name in `name`, not `namespace` — there is no
    // mobile screen for the bare namespaces kind today, so the conversion
    // below covers everything wired into `metricPanelsByKind`.
    final params = _slugParams();

    // Both refresh gestures start at the top of the vertical chart list.
    // Start its first two cards immediately. Each free worker then takes
    // the next card in display order without waiting for the slower one.
    final token = currentCancelToken;
    final pending = <String, PanelStatus>{};
    Future<void>? published;
    var next = 0;

    void publish(String id, PanelStatus value) {
      if (!isFresh(captured)) return;
      if (pending.isEmpty) {
        published = Future<void>.microtask(() {
          if (!isFresh(captured)) return;
          if (!clusterStillPinned(ref)) {
            for (final id in pending.keys.toList()) {
              if (pending[id] is PanelLoaded) {
                pending[id] = PanelFailed(
                  pinnedMismatchMessage(PinPhase.postEmission),
                );
              }
            }
          }
          state = state.copyWith(panels: {...state.panels, ...pending});
          pending.clear();
        });
      }
      pending[id] = value;
    }

    Future<void> worker() async {
      while (next < panels.length && isFresh(captured) && !token.isCancelled) {
        final panel = panels[next++];
        if (!clusterStillPinned(ref)) {
          final message = pinnedMismatchMessage(PinPhase.preEmission);
          publish(
            panel.id,
            PanelFailed('$message This chart was pinned to $pinnedClusterId.'),
          );
          continue;
        }

        PanelStatus status;
        try {
          final result = await repo.queryRangeSlug(
            slug: panel.slug,
            namespace: params.namespace,
            name: params.name,
            start: range.start,
            end: range.end,
            stepSeconds: step,
            clusterIdOverride: _target.clusterId,
            cancelToken: token,
          );
          status = PanelLoaded(result);
        } on DioException catch (e) {
          if (RefreshableController.isCancelException(e)) return;
          final err = e.error;
          status = PanelFailed(
            _humanize(err is ApiError ? err : ApiError.fromDio(e)),
          );
        } on ApiError catch (e) {
          status = PanelFailed(_humanize(e));
        } catch (e) {
          status = PanelFailed(e.toString());
        }
        if (!isFresh(captured) || token.isCancelled) return;
        if (!clusterStillPinned(ref)) {
          status = PanelFailed(pinnedMismatchMessage(PinPhase.postEmission));
        }
        publish(panel.id, status);
      }
    }

    await Future.wait([worker(), worker()]);
    // Pull-to-refresh completes only after the final batch reaches state.
    await published;
  }

  /// Maps the controller target into the (namespace, name) tuple the slug
  /// endpoint expects. Cluster-scoped kinds (nodes) send `name` only.
  ({String? namespace, String name}) _slugParams() {
    if (_target.kind == 'nodes') {
      return (namespace: null, name: _target.name);
    }
    return (namespace: _target.namespace, name: _target.name);
  }

  String _humanize(ApiError e) {
    if (e.statusCode == 502) {
      return 'Prometheus query failed (${e.message}). Retry, or shorten '
          'the time range.';
    }
    if (e.statusCode == 503) {
      return 'Prometheus is not available on this cluster.';
    }
    if (e.statusCode == 404) {
      // F#4 — backend collapses "unknown slug" and "RBAC denied" into the
      // same 404 to prevent slug-catalog enumeration. From the operator's
      // side both possibilities are visible: either mobile is out of sync
      // with the backend Registry, or their RBAC doesn't cover the
      // namespace.
      return 'Metric not available — either you lack list permission on '
          'this resource, or the metric is not configured on this cluster.';
    }
    return e.message;
  }
}

final metricsControllerProvider =
    AutoDisposeNotifierProvider.family<
      MetricsController,
      MetricsState,
      MetricsTarget
    >(MetricsController.new);
