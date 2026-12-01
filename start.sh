#!/bin/sh
# Start the Go launcher binary built by the Paketo go-build buildpack.
# At runtime the binary is not in the app dir; it lives in the go-build layer.
for cand in /tmp/eurobase-paketo/layers/paketo-buildpacks/go-build/targets/bin/launcher /tmp/eurobase-paketo/layers/paketo-buildpacks/go-build/targets/launcher ./launcher; do
  if [ -x "$cand" ]; then
    echo "start.sh: exec $cand" >&2
    exec "$cand"
  fi
done
found=$(find /tmp/eurobase-paketo -name launcher -type f 2>/dev/null | head -n 1)
if [ -n "$found" ] && [ -x "$found" ]; then
  echo "start.sh: exec $found" >&2
  exec "$found"
fi
echo "start.sh: launcher binary not found" >&2
echo "pwd: $(pwd | tr '/' '_')" >&2
echo "PORT=$PORT" >&2
exit 1
