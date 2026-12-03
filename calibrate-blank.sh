#!/bin/sh
#
# Vermisst die Leerseiten-Erkennung: leere weisse Blaetter laufen in jeder
# Farbeinstellung und Aufloesung durch den Einzug. Am Ende steht ein Wert
# fuer SCAN_BLANK_MAX_CELLS, die Messwerte landen als CSV im Datenordner.
#
#   ./calibrate-blank.sh                         alle Einstellungen der Weboberflaeche, je 3 Blatt (36 Blatt)
#   ./calibrate-blank.sh -pages 5 -modes gray -dpi 200,300
#
# Nur starten, wenn gerade niemand scannt. Laeuft scan-station im Container,
# wird die Messung dort ausgefuehrt, sonst mit dem lokalen Programm.
set -eu

container=$(docker ps -q --filter ancestor=scan-station:local 2>/dev/null | head -n1 || true)
if [ -n "$container" ]; then
    exec docker exec -it "$container" scan-station calibrate "$@"
fi

dir=$(dirname "$0")
if [ -x "$dir/scan-station" ]; then
    exec "$dir/scan-station" calibrate "$@"
fi
exec go run "$dir" calibrate "$@"
