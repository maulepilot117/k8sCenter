// Auth state machine + the calls that mutate it. Mirrors
// `frontend/lib/auth.ts`:
//   login()          → /v1/auth/login + fetchCurrentUser()
//   bootstrap()      → body-mode /v1/auth/refresh on cold start
//   logout()         → /v1/auth/logout, then clear local state
//   fetchCurrentUser → /v1/auth/me to populate user + RBAC

import 'package:dio/dio.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../api/api_error.dart';
import '../api/auth_token_holder.dart';
import '../api/dio_client.dart';
import '../notifications/fcm_registration.dart';
import 'auth_state.dart';
import 'secure_storage.dart';
import 'user.dart';

/// Identifies a credential provider for the login form's dropdown.
class AuthProvider {
  const AuthProvider({
    required this.id,
    required this.name,
    required this.kind,
  });

  factory AuthProvider.fromJson(Map<String, dynamic> json) {
    return AuthProvider(
      id: json['id'] as String? ?? 'local',
      name:
          (json['displayName'] ?? json['name'] ?? json['id'] ?? 'Local')
              as String,
      kind: (json['type'] ?? json['kind']) == 'oidc' ? 'oidc' : 'credential',
    );
  }

  final String id;
  final String name;
  final String kind;

  bool get isCredentialProvider => kind == 'credential';
}

class AuthRepository extends Notifier<AuthState> {
  @override
  AuthState build() => const AuthInitializing();

  /// Cold-start bootstrap: try to exchange the persisted refresh token
  /// for an access token via body-mode /v1/auth/refresh, then fetch /me.
  /// On any failure, transition to Unauthenticated.
  Future<void> bootstrap() async {
    final store = ref.read(secureTokenStoreProvider);
    final refreshToken = await store.readRefreshToken();
    if (refreshToken == null) {
      state = const AuthUnauthenticated();
      return;
    }

    try {
      final refreshDio = ref.read(refreshDioProvider);
      final res = await refreshDio.post<Map<String, dynamic>>(
        '/api/v1/auth/refresh',
        data: {'refreshToken': refreshToken},
      );
      final data = res.data?['data'] as Map<String, dynamic>?;
      final newAccess = data?['accessToken'] as String?;
      final newRefresh = data?['refreshToken'] as String?;
      if (newAccess == null) {
        await store.deleteRefreshToken();
        state = const AuthUnauthenticated();
        return;
      }
      ref.read(authTokenHolderProvider).set(newAccess);
      if (newRefresh != null) {
        await store.writeRefreshToken(newRefresh);
      }
      await _hydrateUser();
    } on DioException catch (e) {
      ref.read(authTokenHolderProvider).clear();
      final apiError = ApiError.fromDio(e);
      final status = e.response?.statusCode;
      if (status != 401 && status != 403) {
        // Transient: no response, or a 5xx such as the server's 503 when it
        // cannot check the session (it keeps the session then). Keep the
        // refresh token, as AuthInterceptor does, so the next start can
        // retry rather than signing the user out over a momentary outage.
        state = AuthUnauthenticated(errorMessage: apiError.message);
        return;
      }
      await store.deleteRefreshToken();
      // An expired session signs out quietly; one the require-passkeys
      // policy ended says why (R17).
      state = AuthUnauthenticated(
        errorMessage: apiError.reason == passkeyEnrollmentRequiredReason
            ? apiError.message
            : null,
      );
    }
  }

  Future<void> login({
    required String username,
    required String password,
    String provider = 'local',
  }) async {
    state = const AuthAuthenticating();

    final dio = ref.read(refreshDioProvider);
    try {
      final res = await dio.post<Map<String, dynamic>>(
        '/api/v1/auth/login',
        options: Options(headers: {'X-K8sCenter-Client': 'mobile'}),
        data: {
          'username': username,
          'password': password,
          if (provider != 'local') 'provider': provider,
        },
      );
      final data = res.data?['data'] as Map<String, dynamic>?;
      final accessToken = data?['accessToken'] as String?;
      final refreshToken = data?['refreshToken'] as String?;
      if (accessToken == null) {
        state = const AuthUnauthenticated(
          errorMessage: 'Login response missing access token.',
        );
        return;
      }

      ref.read(authTokenHolderProvider).set(accessToken);
      if (refreshToken != null) {
        await ref
            .read(secureTokenStoreProvider)
            .writeRefreshToken(refreshToken);
      }
      await _hydrateUser();
      // Rollback on hydration failure — mirrors [applyAuthTokens]. Without
      // this, the refresh token survives in secure_storage and the access
      // token survives in authTokenHolder when /v1/auth/me errors after
      // /v1/auth/login succeeds. Next cold-start would silently
      // re-authenticate via /v1/auth/refresh even though the user was
      // told "Sign-in failed". Issue #279.
      if (state is AuthUnauthenticated) {
        ref.read(authTokenHolderProvider).clear();
        await ref.read(secureTokenStoreProvider).deleteRefreshToken();
      }
    } on DioException catch (e) {
      final apiError = ApiError.fromDio(e);
      state = AuthUnauthenticated(errorMessage: apiError.message);
    }
  }

  Future<void> logout() async {
    // Revoke + dispose FCM BEFORE clearing the access token — the DELETE
    // call routes through the authenticated Dio and middleware rejects
    // unauthenticated requests. Best-effort: any failure (Firebase not
    // initialised, network error, 4xx) is swallowed so a flaky push
    // backend can't strand the user signed-in. Audit finding P2-9.
    final fcm = ref.read(fcmRegistrationProvider);
    try {
      await fcm.revokeCurrentDevice();
    } catch (e) {
      // revokeCurrentDevice already swallows DioException internally;
      // this catch is defense-in-depth against unexpected throws so
      // logout always proceeds to the local-clear path below.
    }
    try {
      await fcm.dispose();
    } catch (e) {
      // StreamSubscription.cancel() returns a Future that can complete
      // with an error when the underlying stream has already faulted
      // (Firebase messaging network drop, permission revocation
      // mid-session). Without this guard the rejection would propagate
      // out of logout(), skipping authTokenHolder.clear() and
      // state=Unauthenticated below — the user would stay signed in
      // with live credentials. Code-review finding R-1 (Phase 5).
    }

    final dio = ref.read(dioProvider);
    final store = ref.read(secureTokenStoreProvider);
    // Hold off token refreshes until the local sign-out is done, and let
    // one already running finish first: it may rotate the refresh token,
    // and revoking the token it replaced would leave the new session alive.
    final gate = ref.read(refreshGateProvider);
    await gate.close();
    try {
      // The app has no cookie, so the backend can only end this session
      // when the refresh token travels in the body. A failed read must not
      // stop the local sign-out below.
      String? refreshToken;
      try {
        refreshToken = await store.readRefreshToken();
      } catch (_) {}
      try {
        await dio.post<void>(
          '/api/v1/auth/logout',
          data: refreshToken == null ? null : {'refreshToken': refreshToken},
        );
      } on DioException {
        // Best-effort — proceed to clear local state.
      }
      ref.read(authTokenHolderProvider).clear();
      await store.deleteRefreshToken();
      state = const AuthUnauthenticated();
    } finally {
      gate.open();
    }
  }

  /// Lists ALL configured auth providers (credential + OIDC). The login
  /// screen filters by `kind` to decide which UI surface to render:
  /// credential-style providers feed the dropdown next to the form;
  /// OIDC providers render as separate "Sign in with X" buttons.
  ///
  /// Empty list means the backend is unreachable or no providers are
  /// configured — the login screen falls back to local-only behaviour.
  Future<List<AuthProvider>> listProviders() async {
    final dio = ref.read(refreshDioProvider);
    try {
      final res = await dio.get<Map<String, dynamic>>('/api/v1/auth/providers');
      final data = res.data?['data'];
      if (data is List) {
        return data
            .whereType<Map<String, dynamic>>()
            .map(AuthProvider.fromJson)
            .toList();
      }
    } on DioException {
      // Network or backend down — login screen falls back to local-only.
    }
    return const [];
  }

  /// Public entry point for token-bearing auth flows that bypass
  /// [login] (currently: the OIDC mobile body-mode exchange). Persists
  /// the tokens and triggers a /v1/auth/me hydration so the rest of the
  /// app sees [AuthAuthenticated] with user + RBAC populated.
  ///
  /// Mirrors the post-login tail of [login] without forcing the caller
  /// to also reimplement token storage. On hydration failure the state
  /// transitions to [AuthUnauthenticated] with an error message.
  Future<void> applyAuthTokens({
    required String accessToken,
    required String refreshToken,
  }) async {
    state = const AuthAuthenticating();
    ref.read(authTokenHolderProvider).set(accessToken);
    await ref.read(secureTokenStoreProvider).writeRefreshToken(refreshToken);
    await _hydrateUser();
    // Rollback on hydration failure — don't leave the user "silently
    // signed in" via persisted tokens after a flow they were told failed.
    // Without this, the refresh token survives in secure_storage and the
    // access token survives in authTokenHolder → next cold-start silently
    // re-authenticates against /v1/auth/refresh.
    if (state is AuthUnauthenticated) {
      ref.read(authTokenHolderProvider).clear();
      await ref.read(secureTokenStoreProvider).deleteRefreshToken();
    }
  }

  /// Transitions the auth state to [AuthUnauthenticated] with an error
  /// message derived from the given [message]. Used by main.dart's bootstrap
  /// try/catch to ensure the router transitions OFF the splash screen when
  /// [backendUrlProvider] throws a [StateError] in release builds.
  /// (Finding P1-4)
  void failBootstrap(String message) {
    state = AuthUnauthenticated(errorMessage: 'Configuration error: $message');
  }

  /// Ends a signed-in session the server refused to refresh mid-use. The
  /// [AuthInterceptor] has already cleared the tokens; this moves the app
  /// to sign-in, showing [message] when the refusal carried one (an
  /// enroll-only session under the require-passkeys policy, R17). Only an
  /// [AuthAuthenticated] session is ended: a login, bootstrap or OIDC
  /// exchange in flight settles its own state.
  void sessionEnded({String? message}) {
    if (state is! AuthAuthenticated) return;
    state = AuthUnauthenticated(errorMessage: message);
  }

  Future<void> _hydrateUser() async {
    final dio = ref.read(dioProvider);
    try {
      final res = await dio.get<Map<String, dynamic>>('/api/v1/auth/me');
      final data = res.data?['data'] as Map<String, dynamic>?;
      final userJson = data?['user'] as Map<String, dynamic>?;
      final rbacJson = data?['rbac'] as Map<String, dynamic>?;
      // A password sign-in under the require-passkeys policy gives an
      // enroll-only session, which can only register a passkey. Mobile
      // cannot (KTD18), so it is no session here; callers roll the tokens
      // back on AuthUnauthenticated.
      if (data?['scope'] == 'enroll') {
        state = const AuthUnauthenticated(
          errorMessage: passkeyEnrollmentRequiredMessage,
        );
        return;
      }
      if (userJson == null) {
        state = const AuthUnauthenticated(
          errorMessage: '/auth/me missing user payload.',
        );
        return;
      }
      state = AuthAuthenticated(
        user: UserInfo.fromJson(userJson),
        rbac: RBACSummary.fromJson(rbacJson),
        managedAccess: data?['managedAccess'] == true,
      );
    } on DioException catch (e) {
      final apiError = ApiError.fromDio(e);
      state = AuthUnauthenticated(errorMessage: apiError.message);
    }
  }
}

final authRepositoryProvider = NotifierProvider<AuthRepository, AuthState>(
  AuthRepository.new,
);
