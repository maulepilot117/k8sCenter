import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:math' show max;

import 'package:kubecenter/api/auth_token_holder.dart';
import 'package:kubecenter/api/websocket_client.dart';
import 'package:web_socket_channel/web_socket_channel.dart';

// Exercise the production decoder and isolate scheduling without a network,
// cluster, or real auth material. Only the incoming stream is measured.
class _Channel implements WebSocketChannel {
  final frames = StreamController<dynamic>(sync: true);
  @override
  Stream<dynamic> get stream => frames.stream;
  @override
  final sink = _Sink();
  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

class _Sink implements WebSocketSink {
  @override
  void add(dynamic data) {}
  @override
  Future<void> close([int? code, String? reason]) async {}
  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

int p95(List<int> samples) {
  samples.sort();
  return samples[(samples.length * .95).ceil() - 1];
}

Future<Map<String, Object>> measureSocket({int sustained = 20}) async {
  const burst = 12;
  final frames = List.generate(
    burst,
    (i) => jsonEncode({
      'type': 'event',
      'seq': i,
      'data': List.generate(16384, (j) => [j, 1.25]),
    }),
  );
  final channel = _Channel();
  final client = KubeWebSocketClient(
    path: 'ws/logs',
    backendUrl: 'https://fixture.invalid',
    tokenHolder: AuthTokenHolder()..set('fixture'),
    clusterId: 'local',
    channelFactory: (_, _) => channel,
  );
  final first = <int>[];
  final last = <int>[];
  final gaps = <int>[];
  final clock = Stopwatch()..start();
  var previous = 0;
  var worst = 0;
  void tick() {
    final now = clock.elapsedMicroseconds;
    worst = max(worst, now - previous);
    previous = now;
  }

  final timer = Timer.periodic(const Duration(milliseconds: 1), (_) => tick());
  try {
    for (var round = 0; round <= sustained; round++) {
      var next = 0;
      final received = client.messages.take(burst).forEach((message) {
        final now = clock.elapsedMicroseconds;
        if (next == 0) first.add(now);
        if (message['seq'] != next++ ||
            (message['data'] as List).length != 16384) {
          throw StateError('Out-of-order or incomplete socket burst');
        }
        if (next == burst) last.add(now);
      });
      previous = worst = 0;
      clock.reset();
      for (final raw in frames) {
        channel.frames.add(raw);
      }
      await received.timeout(const Duration(seconds: 30));
      if (next != burst) throw StateError('Socket closed early');
      tick();
      gaps.add(worst);
    }
    return {
      'profile': 'socket-v1',
      'processors': Platform.numberOfProcessors,
      'framesPerBurst': burst,
      'frameChars': frames.first.length,
      'coldFirstUs': first.first,
      'coldLastUs': last.first,
      'coldMaxLoopGapUs': gaps.first,
      'sustainedBursts': sustained,
      'p95FirstUs': p95(first.sublist(1)),
      'p95LastUs': p95(last.sublist(1)),
      'p95MaxLoopGapUs': p95(gaps.sublist(1)),
      'rssBytes': ProcessInfo.currentRss,
      'peakRssBytes': ProcessInfo.maxRss,
    };
  } finally {
    timer.cancel();
    await client.close();
    await channel.frames.close();
  }
}
