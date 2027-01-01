# Mobile decoder and socket benchmarks

From `mobile/`, run `flutter pub get`, then use a fresh process for each sample.

```sh
dart benchmark/run.dart --timings-only
dart benchmark/run.dart
flutter test test/api/gitops_repository_test.dart test/api/mesh_repository_test.dart test/api/websocket_client_test.dart
```

The default run reads allocation profiles from the test VM after each timed model. The timing-only run skips the profile requests, forced collections and explicit VM service flags. For historical comparisons run the same launcher by absolute path from each target's `mobile/` directory, alternating order and keeping the fixture files together.

- `decoder-v1` checks fields and row counts over 100 warmups and 300 measured decodes of 1,000 rows per model. Compare p50 and p95 separately. Use the control to interpret allocation counter noise.
- `socket-v1` replays 12 synthetic large frames through the real socket client using an in-memory channel. The first burst includes cold worker startup. Subsequent bursts report p95 times to first and last delivery and p95 of each burst's largest event-loop gap. The 1 ms timer samples include a final tick to catch fully blocked bursts. The test fails on incomplete or out-of-order messages.
- RSS and peak RSS are process-wide bytes. Compare like-for-like builds and stages.

## ARM devices

Use a dedicated test device with the normal signing configuration. The standalone target uses the app's package ID and synthetic data. Keep it out of distribution builds. Test both sides of the six-processor threshold and record device model, OS, refresh rate, Flutter revision and thermal state.

```sh
flutter run --release -d "$DEVICE_ID" -t benchmark/device.dart
flutter run --profile -d "$DEVICE_ID" -t benchmark/device.dart
```

Collect the JSON output from a fresh launch for each run. The device target extends the socket replay to 200 sustained bursts and measures Flutter scheduler intervals while a ticker runs. These intervals sample UI scheduling and exclude GPU presentation latency. Keep the app foregrounded. Compare CPU time and energy over the same replay using platform profiling tools. Repeat profile builds with and without allocation tracing, reporting release timings separately. Host VM numbers cannot establish ARM or energy results.
