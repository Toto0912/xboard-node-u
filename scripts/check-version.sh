#!/bin/sh
set -eu
cat "$2"
case "$(head -n 1 "$2")" in
  "xboard-node $1 (built "*) ;;
  *) echo "Expected xboard-node $1" >&2; exit 1 ;;
esac
grep -Fxq 'sing-box 1.14.9-xboard.1 (Xboard compatibility patch)' "$2"
grep -Fxq 'Xray 26.11.9 (Xboard compatibility patch)' "$2"
