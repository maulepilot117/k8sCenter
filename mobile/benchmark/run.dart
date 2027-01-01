import 'dart:io';

// Run from the target mobile package. The fixture can live in an archive
// outside the checkout, beside this launcher.
Future<void> main() async {
  final fixture = File.fromUri(Platform.script.resolve('decoders_test.dart'));
  final process = await Process.start(
    Platform.isWindows ? 'flutter.bat' : 'flutter',
    [
      'test',
      '--no-pub',
      '--enable-vmservice',
      '--no-dds',
      '-r',
      'expanded',
      fixture.path,
    ],
    mode: ProcessStartMode.inheritStdio,
  );
  exitCode = await process.exitCode;
}
