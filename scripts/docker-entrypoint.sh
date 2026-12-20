#!/bin/sh
# Apply pending migrations, then start the server, or the start command if one
# is set. A failed migration stops the start, so a build never serves against a
# schema older than it expects.
#
# All of them run in one transaction under an advisory lock, so a failure leaves
# the database as it was, and two replicas starting together are safe.
set -eu
/app/erp-migrate
if [ "$#" -eq 0 ]; then
  exec /app/erp
fi
exec "$@"
