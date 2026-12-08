#!/bin/bash

function database_pidfile {
    # ovsdb-server holds a POSIX lock on its pidfile for its lifetime.
    python3 - "$@" <<'PYCODE'
import errno
import fcntl
import os
import sys
import time

path, action = sys.argv[1:]
if action not in ("running", "clear"):
    sys.exit(f"unsupported pidfile action: {action}")
deadline = time.monotonic() + 5
try:
    while True:
        with open(path, "r+") as pidfile:
            try:
                fcntl.lockf(pidfile, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except OSError as error:
                if error.errno not in (errno.EACCES, errno.EAGAIN):
                    raise
                if action == "running":
                    sys.exit(0)
            else:
                if action == "running":
                    sys.exit(1)
                if os.path.samestat(os.fstat(pidfile.fileno()), os.stat(path)):
                    os.unlink(path)
                    break
        if time.monotonic() >= deadline:
            sys.exit(f"Timed out waiting to clear {path}")
        time.sleep(0.1)
except FileNotFoundError:
    sys.exit(1 if action == "running" else 0)
PYCODE
}

function prepare_database_runtime {
    local socket="$1"
    local pidfile="$2"

    # Only the database behind this role's control socket may be stopped.
    # A numeric PID in a hostPath file can refer to a different pod process.
    if [[ -S "$socket" ]] && ovn-appctl -T 5 -t "$socket" version >/dev/null; then
        # The server can exit after the version probe or close the connection
        # before replying. Its pidfile lock still gates recovery and startup.
        ovn-appctl -T 5 -t "$socket" exit || echo "Could not confirm shutdown through $socket; checking $pidfile" >&2
    fi

    # Remove only an unlocked pidfile so ovn-ctl cannot skip startup when its
    # stale PID happens to refer to another ovsdb-server.
    database_pidfile "$pidfile" clear
}

function check_database_storage {
    local db_name="$1"
    local socket="$2"
    local storage
    storage=$(ovn-appctl -t "$socket" ovsdb-server/get-db-storage-status "$db_name") || return 1
    if [[ "$storage" != "status: ok" ]]; then
        echo "${db_name} health check failed: ${storage:-empty storage status}" >&2
        return 1
    fi
}

function wait_for_local_process {
    local process_label="$1"
    shift
    echo "waiting for ${process_label} process"
    for _ in {1..60}; do
        if "$@" >/dev/null; then
            break
        fi
        sleep 1
    done
    if ! "$@" >/dev/null; then
        echo "${process_label} process did not become ready" >&2
        exit 1
    fi
    while "$@" >/dev/null; do
        sleep 5
    done
    echo "${process_label} process exited" >&2
    exit 1
}
