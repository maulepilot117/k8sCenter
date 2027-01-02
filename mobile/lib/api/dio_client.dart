// Dio client + interceptor stack for the k8sCenter mobile app.
//
// Mirrors `frontend/lib/api.ts`:
//   - Authorization: Bearer <access token> on every request
//   - X-Cluster-ID injected from the active cluster provider
//   - X-Requested-With: XMLHttpRequest on non-GET requests (CSRF gate)
//   - On 401, dedupe concurrent refreshes via a single Completer, retry
//     the original request once, then propagate failure if refresh fails
//   - All errors surface as ApiError so widgets render consistent wording
//
// The refresh client is a separate Dio instance with no interceptors. This
// breaks the recursion that would otherwise fire when /v1/auth/refresh
// returns 401 itself (e.g., rotated token).

import 'dart:async';
import 'dart:io' show InternetAddress;

import 'package:dio/dio.dart';
import 'package:flutter/foundation.dart' show kDebugMode, visibleForTesting;
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../auth/auth_repository.dart';
import '../auth/secure_storage.dart';
import '../cluster/cluster_provider.dart';
import 'api_error.dart';
import 'auth_token_holder.dart';

/// Backend base URL. Defaults to localhost in debug builds; release
/// and profile builds REQUIRE an HTTPS URL via `--dart-define=BACKEND_URL=...`.
/// Silent fallback to localhost in release was finding P1-4 of the
/// 2026-05-22 security audit — a missing dart-define would have
/// pointed release traffic at a local listener (potentially attacker-
/// controlled on a shared device). The provider now fails loudly at
/// first read in non-debug builds rather than silently degrading.
const String _backendUrlFromEnv = String.fromEnvironment(
  'BACKEND_URL',
  defaultValue: '',
);

/// Returns true when [addr] is any loopback address, including
/// IPv4-mapped IPv6 forms (e.g. `::ffff:127.0.0.1`) that Dart's
/// [InternetAddress.isLoopback] does not currently handle.
///
/// Layout of an IPv4-mapped IPv6 address (RFC 4291):
///   bytes 0–9  : zeroes
///   bytes 10–11: 0xff 0xff
///   bytes 12–15: IPv4 address
bool _isLoopbackAddress(InternetAddress? addr) {
  if (addr == null) return false;
  if (addr.isLoopback) return true;
  // Check for IPv4-mapped IPv6 (::ffff:w.x.y.z).
  final raw = addr.rawAddress;
  if (raw.length != 16) return false;
  for (var i = 0; i < 10; i++) {
    if (raw[i] != 0) return false;
  }
  if (raw[10] != 0xff || raw[11] != 0xff) return false;
  // Remaining 4 bytes are the IPv4 address — check via InternetAddress
  // so the 127.0.0.0/8 block is covered, not just 127.0.0.1.
  final ipv4 = InternetAddress.fromRawAddress(raw.sublist(12));
  return ipv4.isLoopback;
}

/// Validates and normalises [raw] as a backend URL.
///
/// In debug builds, an empty [raw] defaults to `http://localhost:8080`.
/// In release/profile builds (when [isDebug] is false) the URL must be
/// a non-empty HTTPS URL that does NOT resolve to any loopback address.
///
/// Loopback detection uses [InternetAddress.tryParse] + [isLoopback] so
/// that all numeric IPv4 forms (127.0.0.0/8, decimal 2130706433,
/// hex 0x7f000001, octal 0177.0.0.1) and IPv6-mapped IPv4
/// (::ffff:127.0.0.1) are rejected canonically.  The string alias
/// `localhost` and the wildcard `0.0.0.0` are caught by a hostname
/// fallback set.
///
/// NOTE: DNS rebinding (attacker.com resolving to 127.0.0.1 at runtime)
/// is NOT defended here — this is a build-time guard on the static URL
/// string, not a runtime DNS-resolution check. (Finding P2-10)
///
/// Exposed as `@visibleForTesting` so unit tests can exercise every
/// branch directly without spinning up a full Riverpod container.
/// (Finding P3-20)
@visibleForTesting
String validateBackendUrl(String raw, {required bool isDebug}) {
  final trimmed = raw.trim();
  if (isDebug) {
    // Debug builds default to localhost for fast iteration.
    return trimmed.isEmpty ? 'http://localhost:8080' : trimmed;
  }
  // Release + profile: require an explicit, non-loopback HTTPS URL.
  if (trimmed.isEmpty) {
    throw StateError(
      'BACKEND_URL is required in release/profile builds. '
      'Pass --dart-define=BACKEND_URL=https://your-backend.example.com '
      'at build time. (Finding P1-4)',
    );
  }
  final uri = Uri.tryParse(trimmed);
  if (uri == null || !uri.hasScheme) {
    throw StateError(
        'BACKEND_URL is not a valid URL: $trimmed (Finding P1-4)');
  }
  if (uri.scheme != 'https') {
    throw StateError(
      'BACKEND_URL must use https in release/profile builds; got "$trimmed" '
      '(Finding P1-4)',
    );
  }
  final host = uri.host.toLowerCase();
  // Catch all numeric loopback forms (127.0.0.0/8, ::1, IPv4-mapped IPv6,
  // decimal/hex/octal integer notation) via InternetAddress, then fall back
  // to string checks for well-known loopback hostnames.
  // NOTE: DNS rebinding (https://attacker.com → 127.0.0.1 at runtime) is
  // NOT defended by this check — that is a runtime concern, not a build-time
  // guard. (Finding P2-10)
  final addr = InternetAddress.tryParse(host);
  final isLoopback = _isLoopbackAddress(addr);
  const loopbackHostnames = {'localhost', '0.0.0.0'};
  if (isLoopback || loopbackHostnames.contains(host)) {
    throw StateError(
      'BACKEND_URL must not point at loopback in release/profile builds; '
      'got "$trimmed" (Finding P1-4)',
    );
  }
  return trimmed;
}

final backendUrlProvider = Provider<String>((ref) {
  return validateBackendUrl(_backendUrlFromEnv, isDebug: kDebugMode);
});

/// Refresh-only Dio. No interceptors so /v1/auth/refresh failures don't
/// recurse through [AuthInterceptor]. Used by [AuthInterceptor] when the
/// access token is rejected.
final refreshDioProvider = Provider<Dio>((ref) {
  final base = ref.watch(backendUrlProvider);
  return Dio(BaseOptions(
    baseUrl: base,
    connectTimeout: const Duration(seconds: 10),
    receiveTimeout: const Duration(seconds: 30),
    contentType: 'application/json',
    headers: {'X-Requested-With': 'XMLHttpRequest'},
  ));
});

/// Primary Dio. Interceptors run in registration order.
///
/// Three timeouts matter for the YAML editor + delete paths added in
/// PR-2b:
///   * `connectTimeout` (10s) — TCP handshake, fine on any network.
///   * `sendTimeout` (30s) — protects YAML uploads from stalling
///     forever on flaky mobile connections. ConfigMaps with multi-MB
///     embedded JSON would otherwise hang the Apply button with no
///     error.
///   * `receiveTimeout` (30s) — default for non-delete responses.
///     `executeAction` overrides this to 90s for `ActionId.delete`
///     because pods with `terminationGracePeriodSeconds > 30` legally
///     keep the backend's k8s call open longer.
final dioProvider = Provider<Dio>((ref) {
  final base = ref.watch(backendUrlProvider);
  final dio = Dio(BaseOptions(
    baseUrl: base,
    connectTimeout: const Duration(seconds: 10),
    sendTimeout: const Duration(seconds: 30),
    receiveTimeout: const Duration(seconds: 30),
    contentType: 'application/json',
  ));

  dio.interceptors.add(ClusterInterceptor(ref));
  dio.interceptors.add(CSRFInterceptor());
  dio.interceptors.add(AuthInterceptor(ref, dio));
  dio.interceptors.add(ErrorMappingInterceptor());

  return dio;
});

/// Adds `X-Cluster-ID: <active>` so multi-cluster routing reaches the
/// right backend. Defaults to `local` in PR-1b; PR-1c hooks the real
/// cluster picker into [activeClusterProvider].
///
/// Honors a pre-set `X-Cluster-ID` header so callers that already pin
/// a cluster (wizards' named-resource pickers, scheduled background
/// fetches keyed on a specific cluster) can override the active value
/// per request. Without this carve-out the interceptor would silently
/// reroute the picker's wire request to whichever cluster the operator
/// last toggled in the picker UI, producing wrong-cluster reads under
/// the wizard's pinned-cluster cache slot.
class ClusterInterceptor extends Interceptor {
  ClusterInterceptor(this.ref);

  final Ref ref;

  @override
  void onRequest(RequestOptions options, RequestInterceptorHandler handler) {
    final path = options.uri.path;
    if (path.startsWith('/api/v1/auth/') || path == '/api/v1/access/targets') {
      options.headers.remove('X-Cluster-ID');
      options.headers.remove('X-Cluster-Generation');
    } else if (!path.startsWith('/api/v1/access/') &&
        !options.headers.containsKey('X-Cluster-ID')) {
      options.headers['X-Cluster-ID'] = ref.read(activeClusterProvider);
    }
    handler.next(options);
  }
}

/// Adds CSRF gate header on state-changing methods. Backend middleware
/// rejects state-changing requests without it.
class CSRFInterceptor extends Interceptor {
  static const _safeMethods = {'GET', 'HEAD', 'OPTIONS'};

  @override
  void onRequest(RequestOptions options, RequestInterceptorHandler handler) {
    final method = options.method.toUpperCase();
    if (!_safeMethods.contains(method)) {
      options.headers['X-Requested-With'] = 'XMLHttpRequest';
    }
    handler.next(options);
  }
}

/// Bearer token injection + 401 retry with refresh dedupe.
///
/// On 401:
///  1. If a refresh is already in flight, await its result and retry once
///  2. Otherwise start a refresh (single concurrent), retry once on success
///  3. On failure, clear the access + refresh tokens and propagate 401 —
///     downstream auth state machine handles the redirect to /login.
/// The one in-flight token refresh, shared by [AuthInterceptor] and
/// sign-out. Sign-out closes the gate, waits for a refresh already running
/// and only then reads the refresh token to revoke, so a refresh that
/// rotates the session mid-sign-out cannot leave the new session alive.
class RefreshGate {
  Future<bool>? _inFlight;
  bool _closed = false;

  /// Runs [refresh], or joins the one already running. Refuses (false)
  /// while sign-out holds the gate closed.
  Future<bool> run(Future<bool> Function() refresh) {
    if (_closed) return Future.value(false);
    final inFlight = _inFlight;
    if (inFlight != null) return inFlight;
    final completer = Completer<bool>();
    _inFlight = completer.future;
    // try/finally guarantees the slot is cleared even if [refresh] throws
    // synchronously, so one throw cannot wedge every later 401 retry.
    unawaited(() async {
      try {
        completer.complete(await refresh());
      } catch (_) {
        completer.complete(false);
      } finally {
        _inFlight = null;
      }
    }());
    return completer.future;
  }

  /// Closes the gate and waits for any refresh already running. Pair with
  /// [open] in a finally.
  Future<void> close() async {
    _closed = true;
    await _inFlight;
  }

  void open() => _closed = false;
}

final refreshGateProvider = Provider<RefreshGate>((ref) => RefreshGate());

class AuthInterceptor extends Interceptor {
  AuthInterceptor(this.ref, this._dio);

  final Ref ref;
  final Dio _dio;

  @override
  void onRequest(RequestOptions options, RequestInterceptorHandler handler) {
    final token = ref.read(authTokenHolderProvider).accessToken;
    if (token != null && !options.headers.containsKey('Authorization')) {
      options.headers['Authorization'] = 'Bearer $token';
    }
    handler.next(options);
  }

  @override
  Future<void> onError(
    DioException err,
    ErrorInterceptorHandler handler,
  ) async {
    final response = err.response;
    // Directory evidence requires an interactive sign-in. A refresh cannot
    // renew it. Never replay a managed mutation or a canceled scoped read.
    if (err.requestOptions.cancelToken?.isCancelled == true ||
        ApiError.fromDio(err).reason == 'membership_renewal_required' ||
        (err.requestOptions.uri.path.startsWith('/api/v1/access/') &&
            err.requestOptions.method != 'GET')) {
      handler.next(err);
      return;
    }
    final shouldRefresh = response?.statusCode == 401 &&
        err.requestOptions.extra['retried'] != true &&
        !err.requestOptions.path.contains('/v1/auth/refresh') &&
        !err.requestOptions.path.contains('/v1/auth/login');

    if (!shouldRefresh) {
      handler.next(err);
      return;
    }

    final refreshed = await _attemptRefresh();
    if (!refreshed || err.requestOptions.cancelToken?.isCancelled == true) {
      handler.next(err);
      return;
    }

    // Retry the original request through the same dio so that the mock
    // adapter (in tests) and the regular interceptor stack apply
    // consistently. Setting extra['retried']=true prevents recursion.
    final clone = err.requestOptions.copyWith();
    clone.extra['retried'] = true;
    final newToken = ref.read(authTokenHolderProvider).accessToken;
    if (newToken != null) {
      clone.headers['Authorization'] = 'Bearer $newToken';
    }
    try {
      final retried = await _dio.fetch<dynamic>(clone);
      handler.resolve(retried);
    } on DioException catch (e) {
      handler.next(e);
    }
  }

  Future<bool> _attemptRefresh() =>
      ref.read(refreshGateProvider).run(_refresh);

  Future<bool> _refresh() async {
    final store = ref.read(secureTokenStoreProvider);
    final refreshToken = await store.readRefreshToken();
    if (refreshToken == null) return false;

    final refreshDio = ref.read(refreshDioProvider);
    try {
      final res = await refreshDio.post<Map<String, dynamic>>(
        '/api/v1/auth/refresh',
        data: {'refreshToken': refreshToken},
      );
      final data = res.data?['data'] as Map<String, dynamic>?;
      final newAccess = data?['accessToken'] as String?;
      final newRefresh = data?['refreshToken'] as String?;
      if (newAccess == null) return false;

      ref.read(authTokenHolderProvider).set(newAccess);
      if (newRefresh != null) {
        await store.writeRefreshToken(newRefresh);
      }
      return true;
    } on DioException catch (e) {
      final status = e.response?.statusCode;
      if (status == 401 || status == 403) {
        // Server genuinely rejected the token (stale or rotated) — clear
        // local state and end the session, so the router moves to sign-in.
        // A refusal under the require-passkeys policy says why (R17).
        await store.deleteRefreshToken();
        ref.read(authTokenHolderProvider).clear();
        final apiError = ApiError.fromDio(e);
        ref.read(authRepositoryProvider.notifier).sessionEnded(
              message: apiError.reason == passkeyEnrollmentRequiredReason
                  ? passkeyEnrollmentRequiredMessage
                  : null,
            );
      }
      // Transient failure (no response = connectivity blip, or 5xx): keep
      // the still-valid refresh token so the next retry can succeed rather
      // than permanently logging the user out on a momentary outage.
      return false;
    }
  }
}

/// Maps DioException → ApiError so callers throw against a single type.
class ErrorMappingInterceptor extends Interceptor {
  @override
  void onError(DioException err, ErrorInterceptorHandler handler) {
    final apiError = ApiError.fromDio(err);
    handler.reject(DioException(
      requestOptions: err.requestOptions,
      response: err.response,
      type: err.type,
      error: apiError,
      message: apiError.message,
    ));
  }
}
