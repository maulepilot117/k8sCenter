// "Volume data" choice shared by the Velero backup and schedule wizards.
// Mirrors `frontend/src/components/velero/VolumeDataField.tsx`.
//
// Velero's `snapshotVolumes` alone saves nothing on a cluster without a
// VolumeSnapshotLocation or CSI snapshot support, and Velero reports no
// warning when it skips every volume. File-system backup
// (`defaultVolumesToFsBackup`, via node-agent) works on any storage. The
// wizard defaults to whichever method `/v1/velero/status` says this
// cluster can use, and warns when the chosen method may save nothing.

import 'package:dio/dio.dart';
import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../api/dio_client.dart';
import '../../theme/kube_theme_builder.dart';
import '../wizard_controller.dart';

/// How a Velero backup saves the data inside persistent volumes.
///
/// - [fsBackup]: node-agent copies the files (`defaultVolumesToFsBackup`).
///   Works on any storage, but only for volumes a running pod mounts.
/// - [snapshot]: the volume provider snapshots each volume
///   (`snapshotVolumes`). Needs a VolumeSnapshotLocation or CSI snapshots.
/// - [none]: only Kubernetes objects are saved.
enum VolumeDataMethod { fsBackup, snapshot, none }

/// The two Backup spec fields a method sets. Both are always sent, so the
/// YAML preview never depends on a backend default.
Map<String, bool> volumeDataFields(VolumeDataMethod method) => {
  'snapshotVolumes': method == VolumeDataMethod.snapshot,
  'defaultVolumesToFsBackup': method == VolumeDataMethod.fsBackup,
};

/// The slice of `GET /api/v1/velero/status` the field needs.
class VeleroVolumeStatus {
  const VeleroVolumeStatus({
    required this.detected,
    required this.vslCount,
    this.nodeAgent,
  });

  factory VeleroVolumeStatus.fromJson(Map<String, dynamic> json) =>
      VeleroVolumeStatus(
        detected: json['detected'] as bool? ?? false,
        vslCount: (json['vslCount'] as num?)?.toInt() ?? 0,
        nodeAgent: json['nodeAgent'] as bool?,
      );

  final bool detected;
  final int vslCount;

  /// True when node-agent runs with a ready pod, false when it is absent
  /// or has none ready, null when it could not be told (remote clusters,
  /// failed lookups). Null is never read as "absent".
  final bool? nodeAgent;
}

/// Per-cluster Velero status, pinned to the wizard's cluster with an
/// explicit `X-Cluster-ID` so a cluster switch cannot retarget it.
/// Errors surface as AsyncError; the field reads that as "cannot check".
final veleroVolumeStatusProvider = FutureProvider.autoDispose
    .family<VeleroVolumeStatus, String>((ref, clusterId) async {
      final cancel = CancelToken();
      ref.onDispose(() {
        if (!cancel.isCancelled) cancel.cancel('status invalidated');
      });
      final res = await ref
          .read(dioProvider)
          .get<Map<String, dynamic>>(
            '/api/v1/velero/status',
            cancelToken: cancel,
            options: Options(headers: {'X-Cluster-ID': clusterId}),
          );
      final data = res.data?['data'];
      if (data is! Map) {
        throw StateError('velero status response has no data');
      }
      return VeleroVolumeStatus.fromJson(Map<String, dynamic>.from(data));
    });

/// The method this cluster can actually use. A running node-agent wins,
/// since it works on any storage. Snapshots only when a snapshot location
/// exists and node-agent is not known to run. Otherwise file-system
/// backup, and the field warns when node-agent is missing or unknown.
VolumeDataMethod defaultVolumeDataMethod(VeleroVolumeStatus? status) {
  if (status?.nodeAgent == true) return VolumeDataMethod.fsBackup;
  if (status != null && status.vslCount > 0) return VolumeDataMethod.snapshot;
  return VolumeDataMethod.fsBackup;
}

/// Why the chosen method may save no volume data here, or null. An
/// unknown is said out loud: a backup that silently holds no volume data
/// is the failure this field exists to prevent.
String? volumeDataWarning(
  VolumeDataMethod method,
  VeleroVolumeStatus? status, {
  bool statusFailed = false,
}) {
  if (method == VolumeDataMethod.none) return null;
  if (statusFailed) {
    return "Could not read Velero's status, so k8sCenter cannot check that "
        'this method will save volume data on this cluster.';
  }
  if (status == null || !status.detected) return null;
  if (method == VolumeDataMethod.fsBackup) {
    if (status.nodeAgent == false) {
      return "Velero's node-agent is not running on this cluster, so "
          'file-system backup has nothing to copy volume data with. Install '
          'or start node-agent, or choose snapshots if a snapshot location '
          'exists.';
    }
    if (status.nodeAgent == null) {
      return "k8sCenter cannot tell whether Velero's node-agent is running on "
          'this cluster. File-system backup needs it: without it, the backup '
          'holds no volume data.';
    }
  }
  if (method == VolumeDataMethod.snapshot && status.vslCount == 0) {
    return 'This cluster has no volume snapshot location. Unless CSI '
        'snapshots are set up for Velero, it will skip every volume without '
        'a warning, and the backup will hold no volume data.';
  }
  return null;
}

/// Adopt-once defaulting for a wizard whose form carries a
/// [VolumeDataMethod]. The form starts on file-system backup and adopts
/// the cluster's default when `/v1/velero/status` answers, until the user
/// picks a method or a preview is built from the form ([beforePreview]). After
/// either, the method is settled: a late status never changes it, so the
/// form always matches the YAML the user reviews.
mixin VolumeDataDefaulting<TForm> on WizardController<TForm> {
  bool volumeDataSettledOf(TForm form);
  TForm withVolumeData(TForm form, {VolumeDataMethod? method, bool? settled});

  @override
  WizardState<TForm> build(WizardKey arg) {
    final initial = super.build(arg);
    final provider = veleroVolumeStatusProvider(arg.clusterId);
    ref.listen(provider, (_, next) => next.whenData(_adoptVolumeDefault));
    // A status already cached for this cluster never reaches the listener,
    // so adopt it into the initial form here.
    final cached = ref.read(provider).valueOrNull;
    if (cached == null) return initial;
    return initial.copyWith(
      form: withVolumeData(
        initial.form,
        method: defaultVolumeDataMethod(cached),
      ),
    );
  }

  void _adoptVolumeDefault(VeleroVolumeStatus status) {
    if (volumeDataSettledOf(state.form) ||
        state.status != WizardStatus.formEditing) {
      return;
    }
    // Direct assignment, not updateForm: this is not a user edit, so it
    // must not clear the step's field errors.
    state = state.copyWith(
      form: withVolumeData(state.form, method: defaultVolumeDataMethod(status)),
    );
  }

  /// The user's pick. Settles the method so a late status cannot change it.
  void setVolumeData(VolumeDataMethod method) =>
      updateForm((f) => withVolumeData(f, method: method, settled: true));

  /// Settles the method when a preview is really about to be built: after
  /// local validation passed, so a Continue that fails validation leaves
  /// it open to a late status (the web's validate-then-touch order).
  @override
  void beforePreview() {
    super.beforePreview();
    if (!volumeDataSettledOf(state.form)) {
      state = state.copyWith(form: withVolumeData(state.form, settled: true));
    }
  }
}

const Map<VolumeDataMethod, String> _labels = {
  VolumeDataMethod.fsBackup: 'File-system backup (node-agent)',
  VolumeDataMethod.snapshot: 'Volume snapshots',
  VolumeDataMethod.none: "Don't back up volume data",
};

const Map<VolumeDataMethod, String> _help = {
  VolumeDataMethod.fsBackup:
      "Velero's node-agent copies the files of every volume a running pod "
      'mounts. Works on any storage, including NFS.',
  VolumeDataMethod.snapshot:
      'The storage provider snapshots each volume. Needs a volume snapshot '
      'location or CSI snapshot support.',
  VolumeDataMethod.none:
      'Only Kubernetes objects are saved. Restores will come back with empty '
      'volumes.',
};

/// The "Volume data" dropdown. Reads the status for [clusterId] only to
/// show help and warnings; adopting the cluster's default is the wizard
/// controller's job, so the form and the reviewed YAML always agree.
class VolumeDataField extends ConsumerWidget {
  const VolumeDataField({
    super.key,
    required this.clusterId,
    required this.value,
    required this.onChanged,
  });

  final String clusterId;
  final VolumeDataMethod value;
  final ValueChanged<VolumeDataMethod> onChanged;

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final colors = Theme.of(context).extension<KubeColors>()!;
    final async = ref.watch(veleroVolumeStatusProvider(clusterId));
    final warning = volumeDataWarning(
      value,
      async.valueOrNull,
      statusFailed: async.hasError,
    );
    return Column(
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        DropdownButtonFormField<VolumeDataMethod>(
          // FormField reads initialValue once; key on the value so a default
          // the controller adopts after the status arrives is shown.
          key: ValueKey(value),
          initialValue: value,
          decoration: InputDecoration(
            labelText: 'Volume data',
            border: const OutlineInputBorder(),
            helperText: _help[value],
            helperMaxLines: 3,
          ),
          items: [
            for (final m in VolumeDataMethod.values)
              DropdownMenuItem(value: m, child: Text(_labels[m]!)),
          ],
          onChanged: (m) {
            if (m != null) onChanged(m);
          },
        ),
        if (warning != null) ...[
          const SizedBox(height: 8),
          Semantics(
            liveRegion: true,
            child: Row(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Icon(
                  Icons.warning_amber_rounded,
                  color: colors.warning,
                  size: 18,
                ),
                const SizedBox(width: 8),
                Expanded(
                  child: Text(
                    warning,
                    style: TextStyle(color: colors.warning, fontSize: 12),
                  ),
                ),
              ],
            ),
          ),
        ],
      ],
    );
  }
}
