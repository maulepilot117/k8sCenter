// Standalone on-device entry point, never imported by the shipping app.
import 'dart:convert';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/scheduler.dart';
import 'package:flutter/widgets.dart';

import 'decoders.dart';
import 'socket.dart';

Future<void> main() async {
  final binding = WidgetsFlutterBinding.ensureInitialized();
  final output = StringBuffer();
  void show(String status) => runApp(
    Directionality(
      textDirection: TextDirection.ltr,
      child: SafeArea(
        child: SingleChildScrollView(
          padding: const EdgeInsets.all(16),
          child: Text(
            '$status\n$output',
            style: const TextStyle(
              inherit: false,
              color: Color(0xFFFFFFFF),
              fontSize: 14,
            ),
          ),
        ),
      ),
    ),
  );

  show('Running mobile benchmarks');
  await binding.endOfFrame;
  void emit(Json row) {
    final line = jsonEncode({
      'mode': kReleaseMode
          ? 'release'
          : kProfileMode
          ? 'profile'
          : 'debug',
      'os': Platform.operatingSystem,
      ...row,
    });
    output.writeln(line);
    debugPrintSynchronously(line);
  }

  for (final entry in decoderFixtures().entries) {
    emit(measureDecoder(entry.key, entry.value));
    await binding.endOfFrame;
  }

  // Measure UI scheduler gaps during socket load separately from the
  // timer-based event-loop samples available in a headless test.
  final gaps = <int>[];
  Duration? previous;
  final ticker = Ticker((elapsed) {
    if (previous != null) gaps.add((elapsed - previous!).inMicroseconds);
    previous = elapsed;
  });
  try {
    ticker.start();
    await binding.endOfFrame;
    final socket = await measureSocket(sustained: 200);
    await binding.endOfFrame;
    emit({
      ...socket,
      'schedulerGaps': gaps.length,
      if (gaps.isNotEmpty) 'p95SchedulerGapUs': p95(gaps),
    });
    show('Mobile benchmarks complete');
  } finally {
    ticker.dispose();
  }
}
