// In-memory access token holder. Riverpod provider so tests can override.
// Access tokens never persist to disk; refresh tokens go through
// SecureStorage (lib/auth/secure_storage.dart).

import 'package:flutter_riverpod/flutter_riverpod.dart';

class AuthTokenHolder {
  String? _accessToken;

  // Long-lived transports must stop synchronously when the session ends.
  // A successful token refresh keeps the same session.
  final _onClear = <void Function()>{};

  void addClearListener(void Function() listener) => _onClear.add(listener);
  void removeClearListener(void Function() listener) =>
      _onClear.remove(listener);

  String? get accessToken => _accessToken;

  void set(String? token) {
    if (token == null) {
      clear();
      return;
    }
    _accessToken = token;
  }

  void clear() {
    _accessToken = null;
    for (final listener in _onClear.toList()) {
      listener();
    }
  }
}

final authTokenHolderProvider = Provider<AuthTokenHolder>((ref) {
  return AuthTokenHolder();
});
