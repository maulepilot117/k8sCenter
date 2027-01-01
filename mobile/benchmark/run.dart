import 'dart:io';

// Run from the target mobile package. The fixture can live in an archive
// outside the checkout, beside this launcher.
Future<void> main(List<String> args) async {
  if (args.isNotEmpty &&
      (args.length != 1 || args.single != '--timings-only')) {
    stderr.writeln('Usage: dart benchmark/run.dart [--timings-only]');
    exitCode = 64;
    return;
  }
  final fixture = File.fromUri(Platform.script.resolve('decoders_test.dart'));
  final process = await Process.start(
    Platform.isWindows ? 'flutter.bat' : 'flutter',
    [
      'test',
      '--no-pub',
      if (args.isEmpty) ...[
        '--enable-vmservice',
        '--no-dds',
      ] else
        '--dart-define=TIMINGS_ONLY=true',
      '-r',
      'expanded',
      fixture.path,
    ],
    mode: ProcessStartMode.inheritStdio,
  );
  exitCode = await process.exitCode;
}
