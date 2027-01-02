// Auth repository tests covering bootstrap, login, refresh, and logout
// state transitions against a mocked Dio adapter.

import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:dio/dio.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:kubecenter/api/api_error.dart';
import 'package:kubecenter/api/auth_token_holder.dart';
import 'package:kubecenter/api/dio_client.dart';
import 'package:kubecenter/auth/auth_repository.dart';
import 'package:kubecenter/auth/auth_state.dart';
import 'package:kubecenter/auth/secure_storage.dart';

import '../support/mock_dio_adapter.dart';

ResponseBody _json(Map<String, dynamic> body, {int status = 200}) {
  return ResponseBody.fromBytes(
    Uint8List.fromList(utf8.encode(jsonEncode(body))),
    status,
    headers: {
      Headers.contentTypeHeader: ['application/json'],
    },
  );
}

({ProviderContainer container, MockDioAdapter mock}) _makeContainer() {
  final mock = MockDioAdapter();
  final container = ProviderContainer(
    overrides: [
      backendUrlProvider.overrideWithValue('http://test'),
      secureTokenStoreProvider.overrideWithValue(InMemoryTokenStore()),
    ],
  );
  // Attach the mock adapter to both Dio instances.
  container.read(refreshDioProvider).httpClientAdapter = mock;
  container.read(dioProvider).httpClientAdapter = mock;
  return (container: container, mock: mock);
}

void main() {
  test('login: success stores tokens and transitions to Authenticated',
      () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);

    mock.onJson(
      'POST',
      '/api/v1/auth/login',
      body: {
        'data': {
          'accessToken': 'access-1',
          'refreshToken': 'refresh-1',
          'expiresIn': 900,
        },
      },
    );
    mock.onJson(
      'GET',
      '/api/v1/auth/me',
      body: {
        'data': {
          'user': {
            'id': 'u1',
            'username': 'admin',
            'provider': 'local',
            'roles': ['admin'],
          },
          'rbac': <String, dynamic>{},
        },
      },
    );

    await container.read(authRepositoryProvider.notifier).login(
          username: 'admin',
          password: 'password1234',
        );

    final state = container.read(authRepositoryProvider);
    expect(state, isA<AuthAuthenticated>());
    expect((state as AuthAuthenticated).user.username, 'admin');
    expect(container.read(authTokenHolderProvider).accessToken, 'access-1');

    final stored = await container
        .read(secureTokenStoreProvider)
        .readRefreshToken();
    expect(stored, 'refresh-1');
    expect(mock.requests.first.headers['X-K8sCenter-Client'], 'mobile');
  });

  test('login: invalid credentials stays Unauthenticated with error message',
      () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);

    mock.on('POST', '/api/v1/auth/login', (_) {
      return _json(
        {
          'error': {'code': 401, 'message': 'invalid credentials'},
        },
        status: 401,
      );
    });

    await container.read(authRepositoryProvider.notifier).login(
          username: 'admin',
          password: 'wrong',
        );

    final state = container.read(authRepositoryProvider);
    expect(state, isA<AuthUnauthenticated>());
    expect((state as AuthUnauthenticated).errorMessage, 'invalid credentials');
    expect(container.read(authTokenHolderProvider).accessToken, isNull);
  });

  // Issue #279 — when /v1/auth/login returns 200 but /v1/auth/me errors
  // (or returns a malformed payload), the credentials path must roll
  // back the tokens it just wrote. Without rollback, the refresh token
  // survives in secure_storage and the user gets silently re-auth'd on
  // next cold-start despite being told "Sign-in failed".
  test(
      'login: rolls back tokens when /auth/me fails after /auth/login succeeds',
      () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);

    mock.onJson(
      'POST',
      '/api/v1/auth/login',
      body: {
        'data': {
          'accessToken': 'leaked-access',
          'refreshToken': 'leaked-refresh',
          'expiresIn': 900,
        },
      },
    );
    mock.on('GET', '/api/v1/auth/me', (_) {
      return _json(
        {
          'error': {'code': 500, 'message': 'hydrate failed'},
        },
        status: 500,
      );
    });

    await container.read(authRepositoryProvider.notifier).login(
          username: 'admin',
          password: 'password1234',
        );

    final state = container.read(authRepositoryProvider);
    expect(state, isA<AuthUnauthenticated>());

    // The critical assertion: no token survives the failed login.
    expect(
      container.read(authTokenHolderProvider).accessToken,
      isNull,
      reason: 'access token must be cleared after hydration failure',
    );
    final stored = await container
        .read(secureTokenStoreProvider)
        .readRefreshToken();
    expect(
      stored,
      isNull,
      reason: 'refresh token must be deleted from secure_storage '
          'after hydration failure (issue #279)',
    );
  });

  test(
      'login: rolls back when /auth/me returns 200 with malformed payload',
      () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);

    mock.onJson(
      'POST',
      '/api/v1/auth/login',
      body: {
        'data': {
          'accessToken': 'leaked-access',
          'refreshToken': 'leaked-refresh',
          'expiresIn': 900,
        },
      },
    );
    // /auth/me returns 200 but the user object is missing — same
    // AuthUnauthenticated transition as a 500, must also roll back.
    mock.onJson(
      'GET',
      '/api/v1/auth/me',
      body: {'data': <String, dynamic>{}},
    );

    await container.read(authRepositoryProvider.notifier).login(
          username: 'admin',
          password: 'password1234',
        );

    expect(container.read(authRepositoryProvider), isA<AuthUnauthenticated>());
    expect(container.read(authTokenHolderProvider).accessToken, isNull);
    final stored = await container
        .read(secureTokenStoreProvider)
        .readRefreshToken();
    expect(stored, isNull);
  });

  test('bootstrap: with no stored token transitions to Unauthenticated',
      () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);

    await container.read(authRepositoryProvider.notifier).bootstrap();
    expect(container.read(authRepositoryProvider), isA<AuthUnauthenticated>());
  });

  test('bootstrap: stored token exchanges via body-mode refresh and hydrates',
      () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);
    await container
        .read(secureTokenStoreProvider)
        .writeRefreshToken('refresh-cold');

    mock.onJson(
      'POST',
      '/api/v1/auth/refresh',
      body: {
        'data': {
          'accessToken': 'access-cold',
          'refreshToken': 'refresh-rotated',
          'expiresIn': 900,
        },
      },
    );
    mock.onJson(
      'GET',
      '/api/v1/auth/me',
      body: {
        'data': {
          'user': {
            'id': 'u1',
            'username': 'admin',
            'provider': 'local',
            'roles': ['admin'],
          },
          'rbac': <String, dynamic>{},
        },
      },
    );

    await container.read(authRepositoryProvider.notifier).bootstrap();
    expect(container.read(authRepositoryProvider), isA<AuthAuthenticated>());
    expect(container.read(authTokenHolderProvider).accessToken, 'access-cold');
    expect(
      await container.read(secureTokenStoreProvider).readRefreshToken(),
      'refresh-rotated',
    );
  });

  test('bootstrap: stale refresh token clears storage and lands at /login',
      () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);
    await container
        .read(secureTokenStoreProvider)
        .writeRefreshToken('stale');

    mock.on('POST', '/api/v1/auth/refresh', (_) {
      return _json(
        {
          'error': {'code': 401, 'message': 'invalid or expired refresh token'},
        },
        status: 401,
      );
    });

    await container.read(authRepositoryProvider.notifier).bootstrap();
    expect(container.read(authRepositoryProvider), isA<AuthUnauthenticated>());
    expect(
      await container.read(secureTokenStoreProvider).readRefreshToken(),
      isNull,
    );
  });

  test('logout: clears tokens and transitions to Unauthenticated', () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);

    container.read(authTokenHolderProvider).set('access-x');
    await container
        .read(secureTokenStoreProvider)
        .writeRefreshToken('refresh-x');

    mock.onJson(
      'POST',
      '/api/v1/auth/logout',
      body: {'data': <String, dynamic>{}},
    );

    await container.read(authRepositoryProvider.notifier).logout();
    expect(container.read(authRepositoryProvider), isA<AuthUnauthenticated>());
    expect(container.read(authTokenHolderProvider).accessToken, isNull);
    // No cookie on mobile: the backend ends the session from the body.
    final logoutReq = mock.requests.lastWhere(
      (r) => r.path.endsWith('/api/v1/auth/logout'),
    );
    expect(logoutReq.data, {'refreshToken': 'refresh-x'});
    expect(
      await container.read(secureTokenStoreProvider).readRefreshToken(),
      isNull,
    );
  });

  test(
      'logout: a refresh already running finishes first, so the rotated '
      'token is the one revoked', () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);

    final store = container.read(secureTokenStoreProvider);
    container.read(authTokenHolderProvider).set('access-x');
    await store.writeRefreshToken('refresh-old');
    mock.onJson(
      'POST',
      '/api/v1/auth/logout',
      body: {'data': <String, dynamic>{}},
    );

    // A refresh that is mid-flight when the user signs out: it rotates the
    // session once the server answers.
    final gate = container.read(refreshGateProvider);
    final answer = Completer<void>();
    final refresh = gate.run(() async {
      await answer.future;
      await store.writeRefreshToken('refresh-new');
      return true;
    });

    final signedOut =
        container.read(authRepositoryProvider.notifier).logout();
    await pumpEventQueue();
    // While sign-out waits, a new refresh is refused rather than started.
    expect(await gate.run(() async => true), isFalse);

    answer.complete();
    expect(await refresh, isTrue);
    await signedOut;

    final logoutReq = mock.requests.lastWhere(
      (r) => r.path.endsWith('/api/v1/auth/logout'),
    );
    expect(logoutReq.data, {'refreshToken': 'refresh-new'});
    expect(await store.readRefreshToken(), isNull);
    // Signed out, the gate opens again for the next session.
    expect(await gate.run(() async => true), isTrue);
  });

  test('logout: with no stored token, sends no body and still signs out',
      () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);
    container.read(authTokenHolderProvider).set('access-x');
    mock.onJson('POST', '/api/v1/auth/logout',
        body: {'data': <String, dynamic>{}});

    await container.read(authRepositoryProvider.notifier).logout();

    final logoutReq = mock.requests
        .lastWhere((r) => r.path.endsWith('/api/v1/auth/logout'));
    expect(logoutReq.data, isNull);
    expect(container.read(authRepositoryProvider), isA<AuthUnauthenticated>());
    expect(container.read(authTokenHolderProvider).accessToken, isNull);
  });

  test('logout: a token store that fails to read still signs out locally',
      () async {
    final mock = MockDioAdapter();
    final store = _UnreadableTokenStore();
    final container = ProviderContainer(
      overrides: [
        backendUrlProvider.overrideWithValue('http://test'),
        secureTokenStoreProvider.overrideWithValue(store),
      ],
    );
    addTearDown(container.dispose);
    container.read(refreshDioProvider).httpClientAdapter = mock;
    container.read(dioProvider).httpClientAdapter = mock;
    container.read(authTokenHolderProvider).set('access-x');
    mock.onJson('POST', '/api/v1/auth/logout',
        body: {'data': <String, dynamic>{}});

    await container.read(authRepositoryProvider.notifier).logout();

    expect(container.read(authRepositoryProvider), isA<AuthUnauthenticated>());
    expect(container.read(authTokenHolderProvider).accessToken, isNull);
    expect(store.deleted, isTrue);
  });

  test('login providers: returns all providers (credential + OIDC)', () async {
    // PR-5c update: listProviders no longer filters out OIDC providers.
    // The login screen filters by `kind` itself: credential providers
    // feed the dropdown, OIDC providers render as separate buttons.
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);

    mock.onJson(
      'GET',
      '/api/v1/auth/providers',
      body: {
        'data': [
          {'id': 'local', 'name': 'Local', 'kind': 'credential'},
          {'id': 'ldap', 'name': 'Corporate LDAP', 'kind': 'credential'},
          {'id': 'oidc-google', 'name': 'Google', 'kind': 'oidc'},
        ],
      },
    );

    final providers =
        await container.read(authRepositoryProvider.notifier).listProviders();
    expect(providers, hasLength(3));
    expect(providers.map((p) => p.id),
        containsAll(['local', 'ldap', 'oidc-google']));
    // Helper-property still tagged correctly for the login-screen filter.
    expect(providers.where((p) => p.isCredentialProvider), hasLength(2));
    expect(providers.where((p) => !p.isCredentialProvider).single.id,
        'oidc-google');
  });

  // Passkey plan U16 (R17, KTD18): under the require-passkeys policy a
  // password sign-in gives an enroll-only session, which mobile cannot use,
  // and body-mode refresh is refused with passkey_enrollment_required.
  test(
    'login: an enroll-only session is refused with the enroll-on-web message',
    () async {
      final (:container, :mock) = _makeContainer();
      addTearDown(container.dispose);

      mock.onJson(
        'POST',
        '/api/v1/auth/login',
        body: {
          'data': {
            'accessToken': 'enroll-access',
            'refreshToken': 'enroll-refresh',
            'expiresIn': 900,
          },
        },
      );
      mock.onJson(
        'GET',
        '/api/v1/auth/me',
        body: {
          'data': {
            'user': {
              'id': 'u2',
              'username': 'bob',
              'provider': 'local',
              'roles': ['viewer'],
            },
            'rbac': null,
            'scope': 'enroll',
          },
        },
      );

      await container
          .read(authRepositoryProvider.notifier)
          .login(username: 'bob', password: 'password1234');

      final state = container.read(authRepositoryProvider);
      expect(state, isA<AuthUnauthenticated>());
      expect(
        (state as AuthUnauthenticated).errorMessage,
        passkeyEnrollmentRequiredMessage,
      );
      expect(container.read(authTokenHolderProvider).accessToken, isNull);
      expect(
        await container.read(secureTokenStoreProvider).readRefreshToken(),
        isNull,
      );
    },
  );

  test(
    'bootstrap: a refresh refused for passkey enrollment says why',
    () async {
      final (:container, :mock) = _makeContainer();
      addTearDown(container.dispose);
      await container
          .read(secureTokenStoreProvider)
          .writeRefreshToken('refresh-cold');

      mock.on('POST', '/api/v1/auth/refresh', (_) {
        return _json({
          'error': {
            'code': 403,
            'message': 'register a passkey to continue',
            'reason': 'passkey_enrollment_required',
          },
        }, status: 403);
      });

      await container.read(authRepositoryProvider.notifier).bootstrap();

      final state = container.read(authRepositoryProvider);
      expect(state, isA<AuthUnauthenticated>());
      expect(
        (state as AuthUnauthenticated).errorMessage,
        passkeyEnrollmentRequiredMessage,
      );
      expect(
        await container.read(secureTokenStoreProvider).readRefreshToken(),
        isNull,
      );
    },
  );

  test('bootstrap: an expired session signs out without a message', () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);
    await container
        .read(secureTokenStoreProvider)
        .writeRefreshToken('refresh-cold');

    mock.on('POST', '/api/v1/auth/refresh', (_) {
      return _json({
        'error': {'code': 401, 'message': 'session expired'},
      }, status: 401);
    });

    await container.read(authRepositoryProvider.notifier).bootstrap();

    final state = container.read(authRepositoryProvider);
    expect(state, isA<AuthUnauthenticated>());
    expect((state as AuthUnauthenticated).errorMessage, isNull);
  });

  // The server answers 503 when it cannot check the session and keeps it;
  // a connectivity blip gets no answer at all. Neither is a sign-out: the
  // refresh token stays so the next start can retry.
  for (final (name, fail) in [
    (
      'a 503 session check',
      (MockDioAdapter mock) => mock.on('POST', '/api/v1/auth/refresh', (_) {
            return _json({
              'error': {'code': 503, 'message': 'session check unavailable, try again'},
            }, status: 503);
          }),
    ),
    (
      'no response',
      (MockDioAdapter mock) => mock.on('POST', '/api/v1/auth/refresh', (req) {
            throw DioException(
              requestOptions: req,
              type: DioExceptionType.connectionTimeout,
            );
          }),
    ),
  ]) {
    test('bootstrap: $name keeps the refresh token', () async {
      final (:container, :mock) = _makeContainer();
      addTearDown(container.dispose);
      await container
          .read(secureTokenStoreProvider)
          .writeRefreshToken('refresh-cold');
      fail(mock);

      await container.read(authRepositoryProvider.notifier).bootstrap();

      final state = container.read(authRepositoryProvider);
      expect(state, isA<AuthUnauthenticated>());
      expect((state as AuthUnauthenticated).errorMessage, isNotNull);
      expect(
        await container.read(secureTokenStoreProvider).readRefreshToken(),
        'refresh-cold',
      );
    });
  }

  test('bootstrap: an expired session clears the refresh token', () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);
    await container
        .read(secureTokenStoreProvider)
        .writeRefreshToken('refresh-cold');
    mock.on('POST', '/api/v1/auth/refresh', (_) {
      return _json({
        'error': {'code': 401, 'message': 'session expired'},
      }, status: 401);
    });

    await container.read(authRepositoryProvider.notifier).bootstrap();

    expect(
      await container.read(secureTokenStoreProvider).readRefreshToken(),
      isNull,
    );
  });

  // A session the interceptor saw refused mid-use ends only when signed in.
  test('sessionEnded: ends a signed-in session and leaves others alone',
      () async {
    final (:container, :mock) = _makeContainer();
    addTearDown(container.dispose);
    final repo = container.read(authRepositoryProvider.notifier);

    repo.sessionEnded(message: 'ignored');
    expect(container.read(authRepositoryProvider), isA<AuthInitializing>());

    mock.onJson('GET', '/api/v1/auth/me', body: {
      'data': {
        'user': {
          'id': 'u1',
          'username': 'admin',
          'provider': 'local',
          'roles': ['admin'],
        },
        'rbac': <String, dynamic>{},
      },
    });
    await repo.applyAuthTokens(accessToken: 'a', refreshToken: 'r');
    expect(container.read(authRepositoryProvider), isA<AuthAuthenticated>());

    repo.sessionEnded(message: passkeyEnrollmentRequiredMessage);
    final state = container.read(authRepositoryProvider);
    expect(state, isA<AuthUnauthenticated>());
    expect(
      (state as AuthUnauthenticated).errorMessage,
      passkeyEnrollmentRequiredMessage,
    );
  });
}

/// A keychain that cannot be read, as after a device restore.
class _UnreadableTokenStore extends InMemoryTokenStore {
  bool deleted = false;

  @override
  Future<String?> readRefreshToken() async =>
      throw StateError('keychain unavailable');

  @override
  Future<void> deleteRefreshToken() async {
    deleted = true;
  }
}
