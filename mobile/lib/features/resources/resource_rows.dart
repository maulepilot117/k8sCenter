import 'dart:collection';

/// Read-only view of one resource response. The phone ListView and tablet
/// paginator request rows by index, so only visible rows need metadata parsed.
/// Never retain row models across responses or cluster switches.
class ResourceRows<T> extends ListBase<T> {
  ResourceRows(this._items, this._build);

  final List<Map<String, dynamic>> _items;
  final T Function(Map<String, dynamic>) _build;

  @override
  int get length => _items.length;

  @override
  T operator [](int index) => _build(_items[index]);

  @override
  set length(int value) => throw UnsupportedError('Read-only resource rows');

  @override
  void operator []=(int index, T value) =>
      throw UnsupportedError('Read-only resource rows');
}
