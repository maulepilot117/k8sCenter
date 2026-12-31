import 'dart:collection';

// LinkedHashMap also permits identity and custom key equality. Compare to
// a literal so AOT can optimize the runtimeType comparison.
final _plainObject = <String, dynamic>{};

/// Borrows a decoded JSON object for synchronous field reads only.
/// Keep a separate copy if the DTO retains the map. Copy other inputs to
/// validate lazy cast views eagerly and restore normal string equality.
Map<String, dynamic> jsonObjectForRead(Map<dynamic, dynamic> value) =>
    value is LinkedHashMap<String, dynamic> &&
            value.runtimeType == _plainObject.runtimeType
        ? value
        : Map<String, dynamic>.from(value);
