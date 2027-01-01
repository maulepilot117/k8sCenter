import 'dart:collection';

// LinkedHashMap also permits identity and custom key equality. Always
// compare with a literal. The JIT benefits from caching the literal's
// type, while AOT optimizes the direct runtimeType == runtimeType check.
final _plainObject = <String, dynamic>{};
final _plainType = _plainObject.runtimeType;
const _aot =
    bool.fromEnvironment('dart.vm.product') ||
    bool.fromEnvironment('dart.vm.profile');

/// Borrows a decoded JSON object for synchronous field reads only.
/// Keep a separate copy if the DTO retains the map. Copy other inputs to
/// validate lazy cast views eagerly and restore normal string equality.
Map<String, dynamic> jsonObjectForRead(Map<dynamic, dynamic> value) =>
    value is LinkedHashMap<String, dynamic> &&
        (_aot
            ? value.runtimeType == _plainObject.runtimeType
            : value.runtimeType == _plainType)
    ? value
    : Map<String, dynamic>.from(value);
