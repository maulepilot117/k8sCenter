import 'package:flutter_test/flutter_test.dart';
import 'package:kubecenter/features/resources/resource_rows.dart';
import 'package:kubecenter/widgets/kube_line_chart.dart';

void main() {
  test(
    'pinch includes endpoints, skips invalid samples and falls back in gaps',
    () {
      MetricsPoint point(int x, double y) =>
          (t: DateTime.fromMillisecondsSinceEpoch(x), v: y);
      final points = [
        point(0, -42),
        point(10, 7),
        point(12, double.nan),
        point(14, double.infinity),
        point(20, -2),
        point(30, 99),
      ];
      expect(visibleYRange(points, 10, 20), (-2.0, 7.0));
      expect(visibleYRange(points, 10, 10), (6.0, 8.0));
      expect(visibleYRange(points, 11, 19), (-42.0, 99.0));
      expect(visibleYRange(points, 40, 50), (-42.0, 99.0));
    },
  );

  test(
    'only accessed rows are constructed and a new scope has its own data',
    () {
      var builds = 0;
      String build(Map<String, dynamic> raw) {
        builds++;
        return raw['name'] as String;
      }

      final rows = ResourceRows(
        List.generate(10000, (i) => <String, dynamic>{'name': 'pod-$i'}),
        build,
      );
      expect(rows.length, 10000);
      expect(builds, 0);
      expect(rows[9999], 'pod-9999');
      expect(builds, 1);
      final replacement = ResourceRows([
        {'name': 'another-cluster'},
      ], build);
      expect(replacement[0], 'another-cluster');
      expect(rows[0], 'pod-0');
      expect(() => rows.clear(), throwsUnsupportedError);
    },
  );
}
