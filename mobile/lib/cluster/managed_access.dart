import 'dart:async';

import 'package:dio/dio.dart';
import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../api/api_error.dart';
import '../api/dio_client.dart';
import '../auth/auth_repository.dart';
import '../auth/oidc_controller.dart';
import '../auth/user.dart';
import '../features/login/login_controller.dart';

const _targetsPath = '/api/v1/access/targets';
const _resources = {
  'pods': 'Pods',
  'services': 'Services',
  'deployments': 'Deployments',
  'replicasets': 'ReplicaSets',
  'statefulsets': 'StatefulSets',
  'daemonsets': 'DaemonSets',
};

class _Target {
  _Target(Map<String, dynamic> row)
    : id = row['id'] as String,
      generation = row['generation'] as String,
      revision = row['revision'] as int,
      status = row['status'] as String,
      namespaces = List<String>.from(row['namespaces'] as List<dynamic>) {
    if (!RegExp(
          r'^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$',
        ).hasMatch(id) ||
        (generation != 'local' &&
            (!generation.endsWith('Z') ||
                DateTime.tryParse(generation) == null)) ||
        revision < 0 ||
        namespaces.toSet().length != namespaces.length ||
        namespaces.any(
          (ns) => !RegExp(r'^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$').hasMatch(ns),
        )) {
      throw const FormatException('Invalid managed target');
    }
  }

  final String id;
  final String generation;
  final int revision;
  final String status;
  final List<String> namespaces;

  bool get ready => status == 'ready' && namespaces.isNotEmpty;
  bool matches(_Target old) =>
      ready &&
      id == old.id &&
      generation == old.generation &&
      revision == old.revision;

  Options get options => Options(
    headers: {'X-Cluster-ID': id, 'X-Cluster-Generation': generation},
  );
}

class _AssignmentsChanged implements Exception {
  const _AssignmentsChanged();
}

class _ManagedClient {
  _ManagedClient(this.dio, this.token);
  final Dio dio;
  final CancelToken token;

  Future<List<_Target>> assignments() async {
    final response = await dio.get<Map<String, dynamic>>(
      _targetsPath,
      cancelToken: token,
    );
    final rows = response.data?['data'] as List<dynamic>;
    final targets = rows
        .map((item) => _Target(item as Map<String, dynamic>))
        .toList();
    if (targets.map((t) => t.id).toSet().length != targets.length) {
      throw const FormatException('Duplicate managed target');
    }
    return targets;
  }

  Future<List<String>> resources(_Target target, String ns) async {
    if (!target.ready || !target.namespaces.contains(ns)) {
      throw const _AssignmentsChanged();
    }
    final response = await dio.get<Map<String, dynamic>>(
      '$_targetsPath/${target.id}/permissions',
      queryParameters: {'namespace': ns},
      options: target.options,
      cancelToken: token,
    );
    final data = response.data?['data'] as Map<String, dynamic>;
    if (data['complete'] != true ||
        data['namespace'] != ns ||
        data['id'] != target.id ||
        data['revision'] != target.revision ||
        data['generation'] != target.generation) {
      throw const _AssignmentsChanged();
    }
    final rules = data['rules'] as List<dynamic>;
    return _resources.keys.where((resource) {
      final group = resource == 'pods' || resource == 'services' ? '' : 'apps';
      return rules.any(
        (r) =>
            r is Map<String, dynamic> &&
            r['resource'] == resource &&
            r['group'] == group &&
            r['subresource'] == '' &&
            (r['verbs'] as List<dynamic>).contains('list'),
      );
    }).toList();
  }

  Future<List<String>> names(_Target target, String ns, String kind) async {
    if (!target.ready ||
        !target.namespaces.contains(ns) ||
        !_resources.containsKey(kind)) {
      throw const _AssignmentsChanged();
    }
    final response = await dio.get<Map<String, dynamic>>(
      '$_targetsPath/${target.id}/namespaces/$ns/$kind',
      options: target.options,
      cancelToken: token,
    );
    final data = response.data?['data'] as Map<String, dynamic>;
    final rows = data['items'] as List<dynamic>;
    final names = <String>[];
    for (final row in rows.cast<Map<String, dynamic>>()) {
      final meta = row['metadata'] as Map<String, dynamic>;
      if (meta['namespace'] != ns) throw const _AssignmentsChanged();
      names.add(meta['name'] as String);
    }
    return names..sort();
  }
}

/// Scope is deliberately session-local. There is no saved cluster, fallback
/// cluster, cluster-wide list or shared resource cache in the managed pilot.
class ManagedAccessScreen extends ConsumerStatefulWidget {
  const ManagedAccessScreen({required this.user, super.key});
  final UserInfo user;

  @override
  ConsumerState<ManagedAccessScreen> createState() => _ManagedAccessState();
}

class _ManagedAccessState extends ConsumerState<ManagedAccessScreen>
    with WidgetsBindingObserver {
  CancelToken? _request;
  Timer? _poll;
  int _retries = 0;
  bool _busy = true;
  bool _renew = false;
  String? _message;
  List<_Target> _targets = [];
  _Target? _target;
  String? _namespace;
  List<String> _kinds = [];
  String? _kind;
  List<String> _names = [];

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    unawaited(_load(discover: true));
  }

  void _cancel() {
    _poll?.cancel();
    _request?.cancel();
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    _cancel();
    super.dispose();
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    if (state == AppLifecycleState.paused) {
      _cancel();
      setState(_clear);
    } else if (state == AppLifecycleState.resumed) {
      if (_renew) {
        ref.read(oidcControllerProvider.notifier).abandonLaunching();
      } else {
        unawaited(_load(discover: true));
      }
    }
  }

  void _clear() {
    _target = null;
    _namespace = null;
    _kinds = [];
    _kind = null;
    _names = [];
  }

  void _select(_Target? target, [String? namespace, String? kind]) {
    _retries = 0;
    _clear();
    _target = target;
    _namespace = namespace;
    _kind = kind;
    unawaited(_load());
  }

  Future<void> _load({bool discover = false}) async {
    _cancel();
    final token = _request = CancelToken();
    final client = _ManagedClient(ref.read(dioProvider), token);
    setState(() {
      _busy = true;
      _message = null;
      _names = [];
      _kinds = [];
    });
    try {
      if (discover) {
        final targets = await client.assignments();
        if (token.isCancelled) return;
        _targets = targets;
        final old = _target;
        if (old != null) {
          _target = targets.where((t) => t.matches(old)).firstOrNull;
          if (_target == null ||
              (_namespace != null &&
                  !_target!.namespaces.contains(_namespace))) {
            throw const _AssignmentsChanged();
          }
        }
      }
      final target = _target;
      final ns = _namespace;
      if (target != null && ns != null) {
        final kinds = await client.resources(target, ns);
        if (token.isCancelled) return;
        if (kinds.isEmpty || (_kind != null && !kinds.contains(_kind))) {
          throw const _AssignmentsChanged();
        }
        _kinds = kinds;
        final kind = _kind ??= kinds.first;
        final names = await client.names(target, ns, kind);
        if (token.isCancelled) return;
        _names = names;
      }
    } catch (error) {
      if (token.isCancelled) return;
      _clear();
      _targets = [];
      final api = error is DioException ? ApiError.fromDio(error) : null;
      _renew =
          api?.reason == 'membership_renewal_required' ||
          api?.statusCode == 401;
      if (_renew) {
        _message =
            'Sign in again to verify group membership. Your account is still available.';
      } else if (error is _AssignmentsChanged ||
          api?.statusCode == 403 ||
          api?.statusCode == 409) {
        _message =
            'Access changed. Refresh and select an assigned cluster again.';
      } else {
        _message =
            'Could not verify cluster access. Check your connection and retry.';
      }
    } finally {
      if (!token.isCancelled && mounted) {
        setState(() => _busy = false);
        final pending = _targets.any((target) => target.status == 'pending');
        if (!_renew &&
            _message == null &&
            (_target != null || (pending && _retries++ < 6))) {
          _poll = Timer(Duration(seconds: _target == null ? 10 : 30), () {
            unawaited(_load(discover: true));
          });
        }
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    final target = _target;
    final ns = _namespace;
    final theme = Theme.of(context);
    return Scaffold(
      appBar: AppBar(
        title: const Text('Cluster access'),
        actions: [
          IconButton(
            tooltip: 'Sign out',
            icon: const Icon(Icons.logout),
            onPressed: () {
              _cancel();
              setState(_clear);
              unawaited(ref.read(authRepositoryProvider.notifier).logout());
            },
          ),
        ],
      ),
      body: SafeArea(
        child: Center(
          child: ConstrainedBox(
            constraints: const BoxConstraints(maxWidth: 720),
            child: ListView(
              padding: const EdgeInsets.all(16),
              children: [
                Text(widget.user.username, style: theme.textTheme.titleMedium),
                Text(widget.user.provider),
                const SizedBox(height: 16),
                if (_busy) const LinearProgressIndicator(),
                if (_message != null) Text(_message!),
                if (_renew)
                  const _Renewal()
                else ...[
                  Row(
                    children: [
                      Expanded(
                        child: Text(
                          'Assigned clusters',
                          style: theme.textTheme.titleLarge,
                        ),
                      ),
                      IconButton(
                        tooltip: 'Refresh',
                        icon: const Icon(Icons.refresh),
                        onPressed: _busy
                            ? null
                            : () {
                                _retries = 0;
                                unawaited(_load(discover: true));
                              },
                      ),
                    ],
                  ),
                  if (!_busy && _targets.isEmpty && _message == null)
                    const Text(
                      'No clusters assigned. Contact your administrator for access.',
                    ),
                  for (final item in _targets)
                    ListTile(
                      selected: item == target,
                      enabled: item.ready,
                      leading: const Icon(Icons.dns_outlined),
                      title: Text(item.id),
                      subtitle: Text(
                        item.ready
                            ? item.namespaces.join(', ')
                            : item.status == 'pending'
                            ? 'Access pending'
                            : 'Access blocked',
                      ),
                      trailing: item == target ? const Icon(Icons.check) : null,
                      onTap: item.ready ? () => _select(item) : null,
                    ),
                  if (target != null) ...[
                    const Divider(),
                    Text('Namespace', style: theme.textTheme.titleMedium),
                    Wrap(
                      spacing: 8,
                      children: [
                        for (final name in target.namespaces)
                          ChoiceChip(
                            label: Text(name),
                            selected: ns == name,
                            onSelected: (_) => _select(target, name),
                          ),
                      ],
                    ),
                  ],
                  if (target != null && ns != null && _kinds.isNotEmpty) ...[
                    const SizedBox(height: 16),
                    Wrap(
                      spacing: 8,
                      children: [
                        for (final kind in _kinds)
                          ChoiceChip(
                            label: Text(_resources[kind]!),
                            selected: kind == _kind,
                            onSelected: (_) => _select(target, ns, kind),
                          ),
                      ],
                    ),
                    if (!_busy && _names.isEmpty)
                      const Text('No resources found.'),
                    for (final name in _names) ListTile(title: Text(name)),
                  ],
                ],
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _Renewal extends ConsumerWidget {
  const _Renewal();

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final state = ref.watch(oidcControllerProvider);
    final providers = ref.watch(authProvidersProvider);
    final busy = state is OIDCFlowLaunching || state is OIDCFlowExchanging;
    return Column(
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        if (state is OIDCFlowError) Text(state.message),
        providers.when(
          data: (items) => Column(
            children: [
              for (final p in items.where((p) => !p.isCredentialProvider))
                FilledButton(
                  onPressed: busy
                      ? null
                      : () => ref
                            .read(oidcControllerProvider.notifier)
                            .startFlow(p.id),
                  child: Text('Sign in with ${p.name}'),
                ),
            ],
          ),
          loading: () => const LinearProgressIndicator(),
          error: (_, stack) => const Text('Provider list unavailable.'),
        ),
        const Text('For password sign-in, sign out and choose your provider.'),
      ],
    );
  }
}
