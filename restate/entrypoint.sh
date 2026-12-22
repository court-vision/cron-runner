#!/bin/sh
# Restate's server, as Dockerfile.restate starts it. Restate signs every request
# it sends to the flows service with its request identity key, and flows serves
# only requests signed with it (RESTATE_IDENTITY_KEYS there holds the public
# half, which Restate logs at startup: "Loaded request identity key",
# kid: publickeyv1_...). The key is made here on the first boot, on Restate's
# volume, and never leaves it. A new volume makes a new key: put its kid in
# flows' RESTATE_IDENTITY_KEYS.
set -eu
key="${RESTATE_BASE_DIR:-/restate-data}/identity/request-identity.pem"
/usr/local/bin/restate-keygen "$key"
export RESTATE_WORKER__INVOKER__REQUEST_IDENTITY_PRIVATE_KEY_PEM_FILE="$key"
exec /usr/local/bin/restate-server "$@"
