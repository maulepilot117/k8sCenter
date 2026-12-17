// VeleroScheduleWizardController tests, including the volume-data method
// on the Backup template step (shared rules are covered in the backup
// wizard's tests).

import 'dart:async';

import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:kubecenter/api/dio_client.dart';
import 'package:kubecenter/auth/secure_storage.dart';
import 'package:kubecenter/wizards/types/velero_schedule/velero_schedule_wizard_controller.dart';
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
  return container.listen(veleroScheduleWizardProvider(_key), (_, _) {});
}

void main() {
  group('VeleroScheduleWizardController', () {
    test('happy path: nightly schedule with production template body', () {
      final (:container, mock: _) = _makeContainer();
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final c = container.read(veleroScheduleWizardProvider(_key).notifier);
      final body = c.toPreviewBody(const VeleroScheduleForm(
        name: 'production-nightly',
        namespace: 'velero',
        schedule: '0 1 * * *',
        includedNamespaces: {'production'},
        ttl: '168h',
        volumeData: VolumeDataMethod.snapshot,
      ));

      expect(body['name'], 'production-nightly');
      expect(body['schedule'], '0 1 * * *');
      expect(body['includedNamespaces'], ['production']);
      expect(body['ttl'], '168h');
      expect(body['snapshotVolumes'], true);
      expect(body['defaultVolumesToFsBackup'], false);
      expect(body.containsKey('paused'), false);
    });

    test('paused emits explicit true', () {
      final (:container, mock: _) = _makeContainer();
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final c = container.read(veleroScheduleWizardProvider(_key).notifier);
      final body = c.toPreviewBody(const VeleroScheduleForm(
        name: 'pn',
        namespace: 'velero',
        schedule: '@hourly',
        paused: true,
      ));
      expect(body['paused'], true);
    });

    test('errorRouter splits step 0 and step 1 fields', () {
      final (:container, mock: _) = _makeContainer();
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final c = container.read(veleroScheduleWizardProvider(_key).notifier);
      expect(c.errorRouter('schedule'), 0);
      expect(c.errorRouter('paused'), 0);
      expect(c.errorRouter('ttl'), 1);
      expect(c.errorRouter('includedNamespaces'), 1);
      expect(c.errorRouter('snapshotVolumes'), 1);
      expect(c.errorRouter('defaultVolumesToFsBackup'), 1);
      expect(c.errorRouter('unknown'), null);
    });

    test('overlapping included/excluded fails step-1 validation', () async {
      final (:container, mock: _) = _makeContainer();
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final notifier =
          container.read(veleroScheduleWizardProvider(_key).notifier);
      // Step 0 OK
      notifier.updateForm((f) => f.copyWith(
            name: 's',
            namespace: 'velero',
            schedule: '0 1 * * *',
          ));
      await notifier.next();
      expect(
          container.read(veleroScheduleWizardProvider(_key)).currentStep, 1);
      // Step 1 conflict
      notifier.updateForm((f) => f.copyWith(
            includedNamespaces: {'app'},
            excludedNamespaces: {'app'},
          ));
      await notifier.next();
      final state = container.read(veleroScheduleWizardProvider(_key));
      expect(state.currentStep, 1);
      expect(state.stepErrors[1]?['includedNamespaces'], isNotNull);
    });

    test('default form sends file-system backup', () {
      final (:container, mock: _) = _makeContainer();
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final c = container.read(veleroScheduleWizardProvider(_key).notifier);
      final body = c.toPreviewBody(
        const VeleroScheduleForm(name: 's', namespace: 'velero'),
      );
      expect(body['defaultVolumesToFsBackup'], true);
      expect(body['snapshotVolumes'], false);
    });

    test('leaving the Schedule step does not settle the method', () async {
      final status = Completer<VeleroVolumeStatus>();
      final (:container, mock: _) = _makeContainer(status: () => status.future);
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      final notifier = container.read(
        veleroScheduleWizardProvider(_key).notifier,
      );
      notifier.updateForm((f) => f.copyWith(name: 's', namespace: 'velero'));
      await notifier.next();
      expect(container.read(veleroScheduleWizardProvider(_key)).currentStep, 1);
      status.complete(
        const VeleroVolumeStatus(detected: true, vslCount: 1, nodeAgent: false),
      );
      await pumpEventQueue();

      final form = container.read(veleroScheduleWizardProvider(_key)).form;
      expect(form.volumeData, VolumeDataMethod.snapshot);
      expect(form.volumeDataSettled, false);
    });

    test('continuing to the preview settles the method', () async {
      final status = Completer<VeleroVolumeStatus>();
      final (:container, :mock) = _makeContainer(status: () => status.future);
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);
      mock.onJson(
        'POST',
        '/api/v1/wizards/velero-schedule/preview',
        body: {
          'data': {'yaml': 'kind: Schedule'},
        },
      );

      final notifier = container.read(
        veleroScheduleWizardProvider(_key).notifier,
      );
      notifier.updateForm((f) => f.copyWith(name: 's', namespace: 'velero'));
      await notifier.next();
      await notifier.next();
      status.complete(
        const VeleroVolumeStatus(detected: true, vslCount: 1, nodeAgent: false),
      );
      await pumpEventQueue();

      final state = container.read(veleroScheduleWizardProvider(_key));
      expect(state.form.volumeData, VolumeDataMethod.fsBackup);
      expect(state.form.volumeDataSettled, true);
      final sent =
          mock.requests.firstWhere((r) => r.path.endsWith('/preview')).data
              as Map<String, dynamic>;
      expect(sent['defaultVolumesToFsBackup'], true);
      expect(sent['snapshotVolumes'], false);
    });

    test("a late status never overrides the user's pick", () async {
      final status = Completer<VeleroVolumeStatus>();
      final (:container, mock: _) = _makeContainer(status: () => status.future);
      addTearDown(container.dispose);
      final sub = _keepAlive(container);
      addTearDown(sub.close);

      container
          .read(veleroScheduleWizardProvider(_key).notifier)
          .setVolumeData(VolumeDataMethod.none);
      status.complete(
        const VeleroVolumeStatus(detected: true, vslCount: 1, nodeAgent: false),
      );
      await pumpEventQueue();

      expect(
        container.read(veleroScheduleWizardProvider(_key)).form.volumeData,
        VolumeDataMethod.none,
      );
    });
  });
}
