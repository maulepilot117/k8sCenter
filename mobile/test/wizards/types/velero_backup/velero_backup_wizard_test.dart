// VeleroBackupWizardController tests. Covers wire body shape,
// included/excluded mutual-exclusion check, TTL validation, and the
// volume-data method (cluster default, user pick, late status).

import 'dart:async';

import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:kubecenter/api/dio_client.dart';
import 'package:kubecenter/auth/secure_storage.dart';
import 'package:kubecenter/wizards/types/velero_backup/velero_backup_wizard_controller.dart';
import 'package:kubecenter/wizards/widgets/volume_data_field.dart';
import 'package:kubecenter/wizards/wizard_controller.dart';

import '../../../support/mock_dio_adapter.dart';

const _key = WizardKey(clusterId: 'local');

({ProviderContainer container, MockDioAdapter mock}) _makeContainer({
  Future<VeleroVolumeStatus> Function()? status,
}) {
  final mock = MockDioAdapter();
  final container = ProviderContainer(
    overrides: [
      backendUrlProvider.overrideWithValue('http://test'),
      secureTokenStoreProvider.overrideWithValue(InMemoryTokenStore()),
      if (status != null)
        veleroVolumeStatusProvider.overrideWith((ref, _) => status()),
    ],
  );
  container.read(dioProvider).httpClientAdapter = mock;
  container.read(refreshDioProvider).httpClientAdapter = mock;
  return (container: container, mock: mock);
}

ProviderSubscription _keepAlive(ProviderContainer container) {
  return container.listen(veleroBackupWizardProvider(_key), (_, _) {});
}

void main() {
  group('VeleroBackupWizardController', () {
    test('happy path: production namespace 168h TTL body', () {
      final (:container, mock: _) = _makeContainer();
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final c = container.read(veleroBackupWizardProvider(_key).notifier);
      final body = c.toPreviewBody(const VeleroBackupForm(
        name: 'production-backup',
        namespace: 'velero',
        includedNamespaces: {'production'},
        ttl: '168h',
        volumeData: VolumeDataMethod.snapshot,
      ));

      expect(body['name'], 'production-backup');
      expect(body['namespace'], 'velero');
      expect(body['includedNamespaces'], ['production']);
      expect(body['ttl'], '168h');
      expect(body['snapshotVolumes'], true);
      expect(body['defaultVolumesToFsBackup'], false);
      expect(body.containsKey('excludedNamespaces'), false);
      expect(body.containsKey('storageLocation'), false);
    });

    test('overlap between included and excluded fails validateLocally',
        () async {
      final (:container, mock: _) = _makeContainer();
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final notifier =
          container.read(veleroBackupWizardProvider(_key).notifier);
      notifier.updateForm((f) => f.copyWith(
            name: 'b',
            namespace: 'velero',
            includedNamespaces: {'app', 'production'},
            excludedNamespaces: {'app'},
          ));
      await notifier.next();

      final state = container.read(veleroBackupWizardProvider(_key));
      expect(state.currentStep, 0);
      expect(state.stepErrors[0]?['includedNamespaces'], isNotNull);
    });

    test('invalid TTL fails validateLocally', () async {
      final (:container, mock: _) = _makeContainer();
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final notifier =
          container.read(veleroBackupWizardProvider(_key).notifier);
      notifier.updateForm((f) => f.copyWith(
            name: 'b',
            namespace: 'velero',
            ttl: 'bogus',
          ));
      await notifier.next();

      final state = container.read(veleroBackupWizardProvider(_key));
      expect(state.currentStep, 0);
      expect(state.stepErrors[0]?['ttl'], isNotNull);
    });

    test('empty TTL is allowed (Velero default applies)', () async {
      final (:container, mock: _) = _makeContainer();
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final c = container.read(veleroBackupWizardProvider(_key).notifier);
      final body = c.toPreviewBody(const VeleroBackupForm(
        name: 'b',
        namespace: 'velero',
      ));
      expect(body.containsKey('ttl'), false);
    });

    test('each volume-data method sends both fields', () {
      final (:container, mock: _) = _makeContainer();
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final c = container.read(veleroBackupWizardProvider(_key).notifier);
      Map<String, dynamic> body(VolumeDataMethod m) => c.toPreviewBody(
        VeleroBackupForm(name: 'b', namespace: 'velero', volumeData: m),
      );

      expect(
        body(VolumeDataMethod.fsBackup),
        containsPair('defaultVolumesToFsBackup', true),
      );
      expect(body(VolumeDataMethod.fsBackup)['snapshotVolumes'], false);
      expect(body(VolumeDataMethod.snapshot)['snapshotVolumes'], true);
      expect(
        body(VolumeDataMethod.snapshot)['defaultVolumesToFsBackup'],
        false,
      );
      expect(body(VolumeDataMethod.none)['snapshotVolumes'], false);
      expect(body(VolumeDataMethod.none)['defaultVolumesToFsBackup'], false);
    });

    test(
      'adopts snapshots when the status has a VSL and no node-agent',
      () async {
        final status = Completer<VeleroVolumeStatus>();
        final (:container, mock: _) = _makeContainer(
          status: () => status.future,
        );
        addTearDown(container.dispose);
        final sub = _keepAlive(container);
        addTearDown(sub.close);

        expect(
          container.read(veleroBackupWizardProvider(_key)).form.volumeData,
          VolumeDataMethod.fsBackup,
        );
        status.complete(
          const VeleroVolumeStatus(
            detected: true,
            vslCount: 1,
            nodeAgent: false,
          ),
        );
        await pumpEventQueue();

        final form = container.read(veleroBackupWizardProvider(_key)).form;
        expect(form.volumeData, VolumeDataMethod.snapshot);
        expect(form.volumeDataSettled, false);
      },
    );

    test(
      'adopts a status that is already cached when the wizard opens',
      () async {
        final (:container, mock: _) = _makeContainer(
          status: () async => const VeleroVolumeStatus(
            detected: true,
            vslCount: 2,
            nodeAgent: false,
          ),
        );
        addTearDown(container.dispose);
        final statusSub = container.listen(
          veleroVolumeStatusProvider('local'),
          (_, _) {},
        );
        addTearDown(statusSub.close);
        await container.read(veleroVolumeStatusProvider('local').future);

        final sub = _keepAlive(container);
        addTearDown(sub.close);
        expect(
          container.read(veleroBackupWizardProvider(_key)).form.volumeData,
          VolumeDataMethod.snapshot,
        );
      },
    );

    test("a late status never overrides the user's pick", () async {
      final status = Completer<VeleroVolumeStatus>();
      final (:container, mock: _) = _makeContainer(status: () => status.future);
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      container
          .read(veleroBackupWizardProvider(_key).notifier)
          .setVolumeData(VolumeDataMethod.none);
      status.complete(
        const VeleroVolumeStatus(detected: true, vslCount: 1, nodeAgent: false),
      );
      await pumpEventQueue();

      expect(
        container.read(veleroBackupWizardProvider(_key)).form.volumeData,
        VolumeDataMethod.none,
      );
    });

    test(
      'Continue settles the method so a late status cannot change it',
      () async {
        final status = Completer<VeleroVolumeStatus>();
        final (:container, :mock) = _makeContainer(status: () => status.future);
        addTearDown(container.dispose);
        final sub = _keepAlive(container);
        addTearDown(sub.close);
        mock.onJson(
          'POST',
          '/api/v1/wizards/velero-backup/preview',
          body: {
            'data': {'yaml': 'kind: Backup'},
          },
        );

        final notifier = container.read(
          veleroBackupWizardProvider(_key).notifier,
        );
        notifier.updateForm((f) => f.copyWith(name: 'b', namespace: 'velero'));
        await notifier.next();
        status.complete(
          const VeleroVolumeStatus(
            detected: true,
            vslCount: 1,
            nodeAgent: false,
          ),
        );
        await pumpEventQueue();

        final state = container.read(veleroBackupWizardProvider(_key));
        expect(state.form.volumeData, VolumeDataMethod.fsBackup);
        expect(state.form.volumeDataSettled, true);
        final sent =
            mock.requests.firstWhere((r) => r.path.endsWith('/preview')).data
                as Map<String, dynamic>;
        expect(sent['defaultVolumesToFsBackup'], true);
      },
    );

    test(
      'a Continue that fails validation leaves the method open to a late '
      'status',
      () async {
        final status = Completer<VeleroVolumeStatus>();
        final (:container, :mock) = _makeContainer(status: () => status.future);
        addTearDown(container.dispose);
        final sub = _keepAlive(container);
        addTearDown(sub.close);

        final notifier = container.read(
          veleroBackupWizardProvider(_key).notifier,
        );
        // No name: validateLocally fails and no preview is requested.
        await notifier.next();
        expect(
          container.read(veleroBackupWizardProvider(_key)).stepErrors[0],
          contains('name'),
        );
        expect(mock.requests.where((r) => r.path.endsWith('/preview')), isEmpty);

        status.complete(
          const VeleroVolumeStatus(
            detected: true,
            vslCount: 1,
            nodeAgent: false,
          ),
        );
        await pumpEventQueue();

        final form = container.read(veleroBackupWizardProvider(_key)).form;
        expect(form.volumeData, VolumeDataMethod.snapshot);
        expect(form.volumeDataSettled, false);
      },
    );

    test('a failed status read keeps file-system backup', () async {
      final (:container, mock: _) = _makeContainer(
        status: () async => throw StateError('boom'),
      );
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);
      await pumpEventQueue();

      expect(
        container.read(veleroBackupWizardProvider(_key)).form.volumeData,
        VolumeDataMethod.fsBackup,
      );
    });
  });

  group('volume-data rules', () {
    const ready = VeleroVolumeStatus(
      detected: true,
      vslCount: 0,
      nodeAgent: true,
    );
    const absent = VeleroVolumeStatus(
      detected: true,
      vslCount: 0,
      nodeAgent: false,
    );
    const unknown = VeleroVolumeStatus(detected: true, vslCount: 0);
    const withVsl = VeleroVolumeStatus(
      detected: true,
      vslCount: 1,
      nodeAgent: false,
    );

    test('default prefers node-agent, then a VSL, then file-system', () {
      expect(defaultVolumeDataMethod(ready), VolumeDataMethod.fsBackup);
      expect(defaultVolumeDataMethod(withVsl), VolumeDataMethod.snapshot);
      expect(defaultVolumeDataMethod(unknown), VolumeDataMethod.fsBackup);
      expect(defaultVolumeDataMethod(null), VolumeDataMethod.fsBackup);
    });

    test('warnings name the case that saves no volume data', () {
      expect(volumeDataWarning(VolumeDataMethod.fsBackup, ready), isNull);
      expect(
        volumeDataWarning(VolumeDataMethod.fsBackup, absent),
        contains('not running'),
      );
      expect(
        volumeDataWarning(VolumeDataMethod.fsBackup, unknown),
        contains('cannot tell'),
      );
      expect(
        volumeDataWarning(VolumeDataMethod.snapshot, absent),
        contains('Unless CSI snapshots'),
      );
      expect(volumeDataWarning(VolumeDataMethod.snapshot, withVsl), isNull);
      expect(
        volumeDataWarning(VolumeDataMethod.fsBackup, null, statusFailed: true),
        contains('Could not read'),
      );
      expect(
        volumeDataWarning(VolumeDataMethod.none, null, statusFailed: true),
        isNull,
      );
    });

    test('status JSON leaves an absent nodeAgent unknown', () {
      final s = VeleroVolumeStatus.fromJson({'detected': true, 'vslCount': 3});
      expect(s.nodeAgent, isNull);
      expect(s.vslCount, 3);
    });
  });

  // The real provider, not an override: the request must be pinned to the
  // wizard's cluster so a cluster switch cannot retarget the default.
  group('veleroVolumeStatusProvider', () {
    test('pins the status request to the given cluster', () async {
      final (:container, :mock) = _makeContainer();
      addTearDown(container.dispose);
      mock.onJson(
        'GET',
        '/api/v1/velero/status',
        body: {
          'data': {'detected': true, 'vslCount': 2, 'nodeAgent': true},
        },
      );
      final sub = container.listen(
        veleroVolumeStatusProvider('remote-1'),
        (_, _) {},
      );
      addTearDown(sub.close);

      final status = await container.read(
        veleroVolumeStatusProvider('remote-1').future,
      );

      expect(status.detected, true);
      expect(status.vslCount, 2);
      expect(status.nodeAgent, true);
      final req = mock.requests.singleWhere(
        (r) => r.path == '/api/v1/velero/status',
      );
      expect(req.method, 'GET');
      expect(req.headers['X-Cluster-ID'], 'remote-1');
    });

    test('a response without data is an error, not an empty status', () async {
      final (:container, :mock) = _makeContainer();
      addTearDown(container.dispose);
      mock.onJson('GET', '/api/v1/velero/status', body: {'metadata': <String, Object>{}});
      final sub = container.listen(
        veleroVolumeStatusProvider('local'),
        (_, _) {},
      );
      addTearDown(sub.close);

      await expectLater(
        container.read(veleroVolumeStatusProvider('local').future),
        throwsA(isA<StateError>()),
      );
    });
  });
}
