#!/bin/bash
# Checks that the README PrometheusRule matches test/promtool/rules.yaml, then runs promtool on it.
# Uses promtool from PATH, or the pinned Prometheus image through docker.
set -euo pipefail

cd "$(dirname "$0")"
PROMETHEUS_IMAGE=quay.io/prometheus/prometheus:v3.5.0@sha256:63805ebb8d2b3920190daf1cb14a60871b16fd38bed42b857a3182bc621f4996

# The spec of the PrometheusRule between the markers, unindented, must equal rules.yaml.
awk '/<!-- prometheus-rule:begin -->/{f=1;next} /<!-- prometheus-rule:end -->/{f=0} f' ../../README.md \
  | sed '/^```/d' | sed -n '/^spec:/,$p' | tail -n +2 | sed 's/^  //' \
  | diff -u rules.yaml - || { echo "README PrometheusRule differs from test/promtool/rules.yaml" >&2; exit 1; }

if command -v promtool >/dev/null; then
  promtool check rules rules.yaml
  promtool test rules rules_test.yaml
else
  docker run --rm -v "$PWD:/w" -w /w --entrypoint promtool "$PROMETHEUS_IMAGE" check rules rules.yaml
  docker run --rm -v "$PWD:/w" -w /w --entrypoint promtool "$PROMETHEUS_IMAGE" test rules rules_test.yaml
fi
