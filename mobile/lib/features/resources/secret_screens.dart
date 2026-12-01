// Secret list + detail. Values masked by default. Tapping Reveal calls
// the per-key audited reveal endpoint (`/v1/resources/secrets/:ns/:name/
// reveal/:key`) so each disclosure is logged server-side, matching the
// web frontend's audit model. The endpoint returns base64: text values are
// decoded and sanitized for BiDi/control characters before render, and
// binary values stay base64 under a label. Copy-to-clipboard requires
// explicit confirm and the clipboard is wiped after 30 seconds.
//
// The detail GET still returns the masked Secret (the YAML tab redacts
// `data`/`stringData` for kind == 'Secret' — see resource_detail_scaffold.dart).

import 'dart:async';
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:go_router/go_router.dart';

import '../../api/api_error.dart';
import '../../api/resource_repository.dart';
import '../../api/yaml_apply_controller.dart';
import '../../cluster/cluster_provider.dart';
import '../../routing/domain_sections.dart';
import '../../theme/kube_theme_builder.dart';
import '../../widgets/empty_states.dart';
import '../../widgets/glass_container.dart';
import '../../widgets/resource_actions_button.dart';
import '../../widgets/resource_detail_scaffold.dart';
import '../../widgets/resource_list_scaffold.dart';
import '../../widgets/resource_table.dart';
import '../../widgets/secure_screen_mixin.dart';
import 'k8s_helpers.dart';

class _SecretRow {
  _SecretRow(this.raw) : meta = K8sMeta.from(raw);
  final Map<String, dynamic> raw;
  final K8sMeta meta;

  String get type => raw['type'] as String? ?? 'Opaque';

  Map<String, String> get encodedData {
    final d = raw['data'] as Map<String, dynamic>? ?? const {};
    return d.map((k, v) => MapEntry(k, '$v'));
  }

  int get keyCount => encodedData.length;
}

class SecretListScreen extends ConsumerWidget {
  const SecretListScreen({super.key, this.namespace});
  final String? namespace;

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final clusterId = ref.watch(activeClusterProvider);
    return Scaffold(
      appBar: AppBar(
        title: Text(namespace == null ? 'Secrets' : 'Secrets · $namespace'),
      ),
      body: ResourceListScaffold(
        providerKey: ResourceListKey(
          clusterId: clusterId,
          kind: 'secrets',
          namespace: namespace,
        ),
        builder: (context, result) {
          final rows = result.items.map(_SecretRow.new).toList();
          return ResourceTable<_SecretRow>(
            items: rows,
            columns: [
              ResourceColumn(label: 'Name', value: (r) => r.meta.name),
              ResourceColumn(label: 'Namespace', value: (r) => r.meta.namespace),
              ResourceColumn(label: 'Type', value: (r) => r.type),
              ResourceColumn(label: 'Keys', value: (r) => '${r.keyCount}'),
              ResourceColumn(
                label: 'Age',
                value: (r) => formatAge(r.meta.creationTimestamp),
              ),
            ],
            onTap: (r) => context.push(
              kindDetailPath(
                clusterId: clusterId,
                kind: 'secrets',
                namespace: r.meta.namespace,
                name: r.meta.name,
              ),
            ),
          );
        },
      ),
    );
  }
}

class SecretDetailScreen extends ConsumerStatefulWidget {
  const SecretDetailScreen({
    super.key,
    required this.namespace,
    required this.name,
  });

  final String namespace;
  final String name;

  @override
  ConsumerState<SecretDetailScreen> createState() => _SecretDetailScreenState();
}

class _SecretDetailScreenState extends ConsumerState<SecretDetailScreen>
    with SecureScreenMixin<SecretDetailScreen> {
  /// Per-key revealed value cache. State is widget-scoped — back-button
  /// out of the screen disposes State, so re-entering the detail starts
  /// fresh with everything masked again.
  final Map<String, RevealedSecretValue> _revealed = {};
  final Set<String> _revealing = {};

  Future<void> _revealKey(String key) async {
    setState(() => _revealing.add(key));
    try {
      final encoded =
          await ref.read(resourceRepositoryProvider).revealSecretKey(
                namespace: widget.namespace,
                name: widget.name,
                key: key,
              );
      if (!mounted) return;
      setState(() {
        _revealed[key] = decodeSecretValue(encoded);
        _revealing.remove(key);
      });
      _syncSensitivity();
    } on ApiError catch (e) {
      if (!mounted) return;
      setState(() => _revealing.remove(key));
      ScaffoldMessenger.of(context).showSnackBar(
        SnackBar(content: Text(_revealFailureText(e))),
      );
    }
  }

  /// The reveal failure snackbar text. Revealing needs a recent identity
  /// confirmation (step-up), which this app cannot perform yet (passkey plan
  /// KTD18), so a `step_up_required` refusal sends the user to the web
  /// rather than reading as a failure.
  static String _revealFailureText(ApiError e) {
    if (e.statusCode == 428 && e.reason == stepUpRequiredReason) {
      return 'Revealing a secret needs you to confirm your identity. '
          'Do this on the web.';
    }
    return 'Reveal failed: ${e.message}';
  }

  void _concealKey(String key) {
    setState(() => _revealed.remove(key));
    _syncSensitivity();
  }

  /// Flips FLAG_SECURE / iOS blur cover from `_revealed.isNotEmpty`. Stays
  /// armed while any key is revealed; clears once the last one is hidden.
  /// Mixin guards idempotency and serializes platform-channel calls — call
  /// site stays fire-and-forget so widget rebuilds don't stall on the
  /// FLAG_SECURE roundtrip.
  void _syncSensitivity() => unawaited(setSensitive(_revealed.isNotEmpty));

  @override
  Widget build(BuildContext context) {
    final clusterId = ref.watch(activeClusterProvider);
    final getKey = ResourceGetKey(
      clusterId: clusterId,
      kind: 'secrets',
      namespace: widget.namespace,
      name: widget.name,
    );
    final get = ref.watch(resourceGetProvider(getKey));
    return get.when(
      loading: () => const Scaffold(body: LoadingState()),
      error: (e, _) => Scaffold(
        appBar: AppBar(title: Text(widget.name)),
        body: ErrorStateView(
          message: e.toString(),
          onRetry: () => ref.invalidate(resourceGetProvider(getKey)),
        ),
      ),
      data: (raw) {
        final s = _SecretRow(raw);
        final colors = Theme.of(context).extension<KubeColors>()!;
        return ResourceDetailScaffold.secret(
          name: s.meta.name,
          namespace: s.meta.namespace,
          uid: s.meta.uid,
          statusLabel: s.type,
          statusColor: colors.warning,
          resource: raw,
          trailingAction: ResourceActionsButton(
            kind: 'secrets',
            namespace: s.meta.namespace,
            name: s.meta.name,
            resource: raw,
          ),
          editableYaml: true,
          applyKey: YamlApplyKey(
            clusterId: clusterId,
            kind: 'secrets',
            namespace: s.meta.namespace,
            name: s.meta.name,
          ),
          overview: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              DetailSection(
                title: 'METADATA',
                child: Column(
                  children: [
                    DetailRow(label: 'Type', value: s.type),
                    DetailRow(
                      label: 'Created',
                      value: s.meta.creationTimestamp.isEmpty
                          ? '—'
                          : '${s.meta.creationTimestamp} (${formatAge(s.meta.creationTimestamp)})',
                    ),
                  ],
                ),
              ),
              DetailSection(
                title: 'DATA (${s.keyCount} keys)',
                child: s.encodedData.isEmpty
                    ? Text(
                        'No data',
                        style: TextStyle(color: colors.textMuted),
                      )
                    : Column(
                        children: [
                          for (final entry in s.encodedData.entries)
                            _SecretKeyTile(
                              keyName: entry.key,
                              revealed: _revealed[entry.key],
                              loading: _revealing.contains(entry.key),
                              onReveal: () => _revealKey(entry.key),
                              onHide: () => _concealKey(entry.key),
                            ),
                        ],
                      ),
              ),
            ],
          ),
        );
      },
    );
  }
}

class _SecretKeyTile extends StatelessWidget {
  const _SecretKeyTile({
    required this.keyName,
    required this.revealed,
    required this.loading,
    required this.onReveal,
    required this.onHide,
  });

  final String keyName;
  final RevealedSecretValue? revealed;
  final bool loading;
  final VoidCallback onReveal;
  final VoidCallback onHide;

  @override
  Widget build(BuildContext context) {
    final colors = Theme.of(context).extension<KubeColors>()!;
    final value = revealed;
    final isRevealed = value != null;
    return ListTile(
      contentPadding: EdgeInsets.zero,
      title: Text(
        keyName,
        style: TextStyle(color: colors.textPrimary, fontSize: 13),
      ),
      subtitle: Padding(
        padding: const EdgeInsets.only(top: 4),
        child: value != null
            ? Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  if (value.binary)
                    Padding(
                      key: ValueKey('secret-binary-$keyName'),
                      padding: const EdgeInsets.only(bottom: 2),
                      child: Text(
                        'Binary data, shown as base64',
                        style: TextStyle(
                          color: colors.textMuted,
                          fontSize: 11,
                          fontStyle: FontStyle.italic,
                        ),
                      ),
                    ),
                  Text(
                    value.text,
                    key: ValueKey('secret-value-$keyName'),
                    style: TextStyle(
                      color: colors.textSecondary,
                      fontSize: 12,
                      fontFamily: 'monospace',
                    ),
                  ),
                ],
              )
            : Semantics(
                label: 'masked value',
                child: ExcludeSemantics(
                  child: Text(
                    '•' * 12,
                    style: TextStyle(
                      color: colors.textSecondary,
                      fontSize: 12,
                      fontFamily: 'monospace',
                    ),
                  ),
                ),
              ),
      ),
      trailing: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          if (value != null)
            IconButton(
              key: ValueKey('secret-copy-$keyName'),
              icon: const Icon(Icons.copy, size: 18),
              tooltip: 'Copy value',
              // Copies exactly what is shown: the sanitized decoded text,
              // or the base64 for binary data.
              onPressed: () => _confirmCopy(context, keyName, value.text),
            ),
          if (loading)
            const SizedBox(
              width: 24,
              height: 24,
              child: CircularProgressIndicator(strokeWidth: 2),
            )
          else
            TextButton(
              key: ValueKey('secret-toggle-$keyName'),
              onPressed: isRevealed ? onHide : onReveal,
              child: Text(isRevealed ? 'Hide' : 'Reveal'),
            ),
        ],
      ),
    );
  }

  Future<void> _confirmCopy(
    BuildContext context,
    String key,
    String value,
  ) async {
    final messenger = ScaffoldMessenger.of(context);
    final colors = Theme.of(context).extension<KubeColors>()!;
    final ok = await showDialog<bool>(
      context: context,
      barrierColor: colors.glassScrim,
      // A bare Dialog (unlike AlertDialog) names no route for screen
      // readers and provides no content scrolling; restore both.
      builder: (ctx) => Dialog(
        backgroundColor: Colors.transparent,
        child: GlassContainer(
          child: Semantics(
            scopesRoute: true,
            namesRoute: true,
            explicitChildNodes: true,
            label: 'Copy secret to clipboard?',
            child: Padding(
              padding: const EdgeInsets.all(24),
              child: Column(
                mainAxisSize: MainAxisSize.min,
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Text(
                    'Copy secret to clipboard?',
                    style: TextStyle(
                      color: colors.textPrimary,
                      fontSize: 17,
                      fontWeight: FontWeight.w600,
                    ),
                  ),
                  const SizedBox(height: 12),
                  Flexible(
                    child: SingleChildScrollView(
                      child: Text(
                        'The value for `$key` will be placed on the system '
                        'clipboard and wiped after 30 seconds.\n\n'
                        'On Android the clipboard may be readable by other '
                        'apps. On iOS it may sync to other Apple devices via '
                        'Universal Clipboard.',
                        style: TextStyle(
                          color: colors.textSecondary,
                          fontSize: 14,
                          height: 1.4,
                        ),
                      ),
                    ),
                  ),
                  const SizedBox(height: 20),
                  Row(
                    mainAxisAlignment: MainAxisAlignment.end,
                    children: [
                      TextButton(
                        onPressed: () => Navigator.of(ctx).pop(false),
                        style: TextButton.styleFrom(
                          foregroundColor: colors.textSecondary,
                        ),
                        child: const Text('Cancel'),
                      ),
                      const SizedBox(width: 8),
                      FilledButton(
                        onPressed: () => Navigator.of(ctx).pop(true),
                        style: FilledButton.styleFrom(
                          backgroundColor: colors.accent,
                          foregroundColor: colors.bgBase,
                        ),
                        child: const Text('Copy'),
                      ),
                    ],
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
    if (ok != true) return;
    await Clipboard.setData(ClipboardData(text: value));
    messenger.showSnackBar(
      const SnackBar(
        content: Text('Copied. Clipboard will clear in 30 seconds.'),
      ),
    );
    // Best-effort wipe — fails silently if app is backgrounded.
    Future.delayed(const Duration(seconds: 30), () async {
      final cur = await Clipboard.getData(Clipboard.kTextPlain);
      if (cur?.text == value) {
        await Clipboard.setData(const ClipboardData(text: ''));
      }
    });
  }
}

/// A revealed Secret value, ready to display and copy.
///
/// `text` is what to display and copy, always sanitized: the decoded text,
/// or, when `binary` is true (the bytes are not valid UTF-8, or the base64
/// is malformed), the value as received.
typedef RevealedSecretValue = ({String text, bool binary});

/// Turns the reveal endpoint's value into something safe to show.
///
/// The endpoint (`GET /api/v1/resources/secrets/{ns}/{name}/reveal/{key}`)
/// returns the key's bytes base64-encoded. Text values are decoded and
/// passed through [sanitizeSecretValue]; anything that is not valid UTF-8
/// (a keystore, a DER certificate) is shown as the base64 it arrived as and
/// flagged binary. Mirrors `decodeSecretValue` in
/// `frontend/lib/secret-reveal.ts`.
///
/// The fallback is sanitized too. Valid base64 is plain ASCII, so that is a
/// no-op for it, but a malformed response can carry anything, and it must
/// not reach the screen or the clipboard with BiDi or control characters
/// intact.
@visibleForTesting
RevealedSecretValue decodeSecretValue(String encoded) {
  RevealedSecretValue asReceived() =>
      (text: sanitizeSecretValue(encoded), binary: true);
  final List<int> bytes;
  try {
    bytes = base64.decode(encoded);
  } on FormatException {
    return asReceived();
  }
  try {
    return (text: sanitizeSecretValue(utf8.decode(bytes)), binary: false);
  } on FormatException {
    return asReceived();
  }
}

/// Escapes BiDi controls and other invisible/control characters in
/// revealed Secret values so a Trojan-Source-style payload (e.g., a
/// password followed by U+202E RIGHT-TO-LEFT OVERRIDE then a suffix
/// reversing visual order) can't trick an operator into copying a
/// different string than they see.
@visibleForTesting
String sanitizeSecretValue(String input) {
  final sb = StringBuffer();
  for (final code in input.runes) {
    if (_isUnsafe(code)) {
      sb.write('\\u${code.toRadixString(16).padLeft(4, '0')}');
    } else {
      sb.writeCharCode(code);
    }
  }
  return sb.toString();
}

bool _isUnsafe(int code) {
  // C0 controls except \t, \n, \r.
  if (code < 0x20 && code != 0x09 && code != 0x0A && code != 0x0D) return true;
  // DEL.
  if (code == 0x7F) return true;
  // C1 controls.
  if (code >= 0x80 && code <= 0x9F) return true;
  // BiDi formatting characters (Trojan-Source vector).
  const bidi = {
    0x202A, // LRE
    0x202B, // RLE
    0x202C, // PDF
    0x202D, // LRO
    0x202E, // RLO
    0x2066, // LRI
    0x2067, // RLI
    0x2068, // FSI
    0x2069, // PDI
  };
  if (bidi.contains(code)) return true;
  // Zero-width characters.
  const zeroWidth = {0x200B, 0x200C, 0x200D, 0xFEFF};
  if (zeroWidth.contains(code)) return true;
  return false;
}
