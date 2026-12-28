# Older Panel units call redis-cli without authentication. For one systemd
# operation, clear only that exact hook. Keep custom hooks and Sentinel intact.
redis_systemctl() (
  unit=$1
  action=$2
  case "$unit" in
    aifar-redis) ;;
    aifar-redis-[0-9]*) case "${unit#aifar-redis-}" in *[!0-9]*) return 1 ;; esac ;;
    *) return 1 ;;
  esac
  state=$(systemctl show -p LoadState --value "$unit") || return 1
  if [ "$state" = not-found ]; then
    [ "$action" = disable ]
    return
  fi
  definition=$(systemctl cat "$unit") || return 1
  if printf '%s\n' "$definition" | awk '
    /^ExecStart=\/.*\/bin\/redis-server / { server++ }
    /^[[:space:]]*ExecStop[[:space:]]*=/ { stops++ }
    /^ExecStop=\/[^[:space:]]*\/bin\/redis-cli -p [0-9]+ shutdown$/ { legacy++ }
    END { exit !(server == 1 && stops == 1 && legacy == 1) }
  '; then
    dir="/run/systemd/system/$unit.service.d"
    $SUDO mkdir -p "$dir" || return 1
    override=$($SUDO mktemp "$dir/zz-aifar-stop-XXXXXX.conf") || return 1
    cleanup_redis_stop() {
      status=$?
      $SUDO rm -f -- "$override" || status=1
      $SUDO systemctl daemon-reload || status=1
      exit "$status"
    }
    trap cleanup_redis_stop EXIT
    printf '%s\n' '[Service]' 'ExecStop=' 'KillSignal=SIGTERM' 'KillMode=mixed' | $SUDO tee "$override" >/dev/null || return 1
    $SUDO systemctl daemon-reload || return 1
  fi
  case "$action" in
    disable) $SUDO systemctl disable --now "$unit" ;;
    restart) $SUDO systemctl restart "$unit" ;;
    *) return 1 ;;
  esac
)
