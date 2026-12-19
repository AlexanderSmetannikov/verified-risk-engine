#!/usr/bin/env bash
set -euo pipefail
mkdir -p tools
f=$(mktemp tools/tlc.XXXXXX)
trap 'rm -f "$f"' EXIT
curl -fsSL --retry 2 -o "$f" https://github.com/tlaplus/tlaplus/releases/download/v1.8.0/tla2tools.jar
expected=b6cd3c359d6b9f5ee8af6699fb8e0e87606cbbff644954fbe79fd8f4b68da6f7
if command -v sha256sum >/dev/null; then
    echo "$expected  $f" | sha256sum --check -
else
    echo "$expected  $f" | shasum -a 256 -c -
fi
mv "$f" tools/tla2tools.jar

