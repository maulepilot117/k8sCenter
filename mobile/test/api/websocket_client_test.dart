import 'dart:async';
import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:kubecenter/api/auth_token_holder.dart';
import 'package:kubecenter/api/websocket_client.dart';
import 'package:web_socket_channel/web_socket_channel.dart';

class _Channel implements WebSocketChannel {
  final frames = StreamController<dynamic>(sync: true);
  @override
  Stream<dynamic> get stream => frames.stream;
  @override
  final _Sink sink = _Sink();
  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

class _Sink implements WebSocketSink {
  final sent = <dynamic>[];
  bool closed = false;
  @override
  void add(dynamic frame) => sent.add(frame);
  @override
  Future<void> close([int? code, String? reason]) async {
    closed = true;
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

void main() {
  late AuthTokenHolder holder;
  late KubeWebSocketClient client;
  final channels = <_Channel>[];
  final large = jsonEncode({'type': 'log', 'seq': 1, 'data': 'x' * 80000});

  setUp(() {
    channels.clear();
    holder = AuthTokenHolder()..set('first');
    client = KubeWebSocketClient(
      backendUrl: 'https://unit.invalid',
      path: 'ws/logs',
      tokenHolder: holder,
      clusterId: 'pinned',
      initialBackoff: Duration.zero,
      channelFactory: (uri, headers) {
        expect(uri.scheme, 'wss');
        expect(headers['X-Cluster-ID'], 'pinned');
        final channel = _Channel();
        channels.add(channel);
        return channel;
      },
    );
  });
  tearDown(() async {
    await client.close();
    for (final channel in channels) {
      await channel.frames.close();
    }
  });

  test(
    'small frames and malformed data cannot reorder a large decode',
    () async {
      final frames = channels.single.frames;
      final result = client.messages.map((e) => e['seq']).take(3).toList();
      frames.add('{"seq":0}');
      frames.add(large);
      frames.add('bad json');
      frames.add('[' * 80000);
      frames.add('{"seq":2}');
      expect(await result, [0, 1, 2]);
    },
  );

  test('mixed-size frames stay ordered across decode groups', () async {
    final frames = channels.single.frames;
    final result = client.messages
        .map((event) => event['seq'])
        .take(11)
        .toList();
    for (var i = 0; i < 10; i++) {
      frames.add(
        jsonEncode({'seq': i, 'data': 'x' * (i.isEven ? 400000 : 70000)}),
      );
      if (i == 4) frames.add('!' * 80000);
    }
    frames.add('{"seq":10}');
    expect(await result, List.generate(11, (i) => i));
  });

  test('logout discards queued frames even after a new login', () async {
    final events = client.messages.toList();
    final channel = channels.single;
    channel.frames.add(large);
    channel.frames.add('{"seq":2}');
    holder.clear();
    holder.set('other');
    expect(await events, isEmpty);
    expect(channel.sink.closed, isTrue);
    expect(channels, hasLength(1));
  });

  test(
    'token rotation permits reconnect, old channel cannot publish',
    () async {
      final old = channels.single;
      final opened = client.state.firstWhere(
        (state) => state == WebSocketState.reconnecting,
      );
      holder.set('rotated');
      old.frames.addError(StateError('disconnect'));
      await opened;
      await pumpEventQueue();
      expect(channels, hasLength(2));
      expect(
        channels.last.sink.sent.single,
        jsonEncode({'type': 'auth', 'token': 'rotated'}),
      );
      final result = client.messages.first;
      old.frames.add('{"seq":0}');
      channels.last.frames.add('{"seq":3}');
      expect((await result)['seq'], 3);
    },
  );

  test('logout during a full decode group discards the entire queue', () async {
    final events = client.messages.toList();
    final channel = channels.single;
    for (var i = 0; i < 8; i++) {
      channel.frames.add(large);
    }
    expect(channel.frames.isPaused, isTrue);
    holder.clear();
    holder.set('next');
    expect(await events, isEmpty);
    expect(channel.sink.closed, isTrue);
    expect(channels, hasLength(1));
  });

  test('ordered groups cross the byte bound and drain before EOF', () async {
    final frames = channels.single.frames;
    final items = client.messages.take(11).map((e) => e['seq']).toList();
    for (var i = 0; i < 11; i++) {
      frames.add(
        jsonEncode({'seq': i, 'data': 'x' * (i == 5 ? 1090000 : 80000)}),
      );
    }
    unawaited(frames.close());
    expect(await items, List.generate(11, (i) => i));
  });

  test('fatal auth frame closes the socket without retry', () async {
    final result = expectLater(
      client.messages,
      emitsInOrder([
        emitsError(isA<WebSocketError>().having((e) => e.fatal, 'fatal', true)),
        emitsDone,
      ]),
    );
    channels.single.frames.add(
      jsonEncode({
        'type': 'error',
        'message': 'permission denied',
        'pad': 'x' * 80000,
      }),
    );
    // Fill the entire parallel decode group. A fatal first frame must
    // suppress every later result even if a worker finishes out of order.
    for (var i = 0; i < 3; i++) {
      channels.single.frames.add(large);
    }
    await result;
    await pumpEventQueue();
    expect(channels, hasLength(1));
    expect(channels.single.sink.closed, isTrue);
  });
}
