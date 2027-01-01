// Run through benchmark/run.dart so allocation counters are available.
import 'dart:async';
import 'dart:convert';
import 'dart:developer';
import 'dart:io';
import 'dart:isolate';

import 'package:flutter_test/flutter_test.dart';

import 'decoders.dart';
import 'socket.dart';

void main() {
  test('decoder-v1', () async {
    const timingsOnly = bool.fromEnvironment('TIMINGS_ONLY');
    late final WebSocket vm;
    late final StreamIterator<dynamic> input;
    late final String id;
    if (!timingsOnly) {
      final uri = (await Service.getInfo()).serverWebSocketUri;
      if (uri == null) {
        throw StateError(
          'Run dart benchmark/run.dart with the VM service enabled',
        );
      }
      vm = await WebSocket.connect(uri.toString());
      input = StreamIterator<dynamic>(vm);
      addTearDown(() async {
        await input.cancel();
        await vm.close();
      });
      id = Service.getIsolateId(Isolate.current)!;
    }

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

    for (final entry in decoderFixtures().entries) {
      final name = entry.key;
      final decode = entry.value;
      final row = measureDecoder(name, decode);
      row['allocationProfiles'] = !timingsOnly;
      if (timingsOnly) {
        stdout.writeln(jsonEncode(row));
        continue;
      }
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
          ...row,
          'allocationsPerDecode': {
            for (final e in end.entries) e.key: e.value - (start[e.key] ?? 0),
          },
        }),
      );
    }

    stdout.writeln(
      jsonEncode({
        ...await measureSocket(),
        'allocationProfiles': !timingsOnly,
      }),
    );
  });
}
