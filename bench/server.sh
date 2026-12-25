#!/usr/bin/env bash
# bench/server.sh -- cache-server control, run on the server host by compare.py.
#
#   server.sh start    <buildcache|vearutop> <dir> <bindir> <certdir> <port>
#   server.sh stop     <dir>
#   server.sh snapshot <dir>    save the current store as the seed state
#   server.sh reset    <dir>    restore the store to the seed state
#   server.sh wipe     <dir>    empty the store and drop the seed
#
# <dir> holds store/ (live), seed/ (snapshot), server.pid and server.log.
set -euo pipefail
cmd="$1"; shift
case "$cmd" in
start)
    tool="$1" dir="$2" bin="$3" certs="$4" port="$5"
    mkdir -p "$dir/store"
    if [[ "$tool" == buildcache ]]; then
        args=("$bin/cacheserver" -dir "$dir/store" -socket "$dir/s.sock" -max-size 0
              -tcp-addr ":$port" -tls-cert "$certs/server.pem" -tls-key "$certs/server-key.pem"
              -tls-client-ca "$certs/ca.pem")
    else
        args=("$bin/gocacheprog" -http ":$port" -cache-dir "$dir/store" -auth-token bench)
    fi
    nohup "${args[@]}" >>"$dir/server.log" 2>&1 </dev/null &
    echo $! >"$dir/server.pid"
    for _ in $(seq 100); do
        if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then exit 0; fi
        kill -0 "$(cat "$dir/server.pid")" 2>/dev/null || break
        sleep 0.1
    done
    echo "server did not start:" >&2; tail -5 "$dir/server.log" >&2; exit 1 ;;
stop)
    dir="$1"
    [[ -f "$dir/server.pid" ]] || exit 0
    pid="$(cat "$dir/server.pid")"; kill "$pid" 2>/dev/null || true
    for _ in $(seq 150); do kill -0 "$pid" 2>/dev/null || break; sleep 0.1; done
    if kill -0 "$pid" 2>/dev/null; then echo "server $pid did not stop" >&2; exit 1; fi
    rm -f "$dir/server.pid" ;;
snapshot) mkdir -p "$1/seed"; rsync -a --delete "$1/store/" "$1/seed/" ;;
reset)    mkdir -p "$1/store"; rsync -a --delete "$1/seed/" "$1/store/" ;;
wipe)     rm -rf "${1:?}/store" "${1:?}/seed"; mkdir -p "$1/store" ;;
*) echo "unknown command $cmd" >&2; exit 2 ;;
esac
