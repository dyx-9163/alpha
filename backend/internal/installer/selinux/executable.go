package selinux

// ServiceExecutable is opt-in. Only fix unlabelled service entry points,
// never a whole deployment tree, custom policy types, or shared data.
func ServiceExecutable() string {
	return `
label_service_executable() {
  command -v getenforce >/dev/null 2>&1 || return 0
  [ "$(getenforce)" != Disabled ] || return 0
  for executable in "$@"; do
    context="$($SUDO stat -c %C -- "$executable")" || return 1
    case "$context" in
      *:default_t:*) ;;
      *) continue ;;
    esac
    $SUDO test -f "$executable" && ! $SUDO test -L "$executable" || return 1
    if command -v semanage >/dev/null 2>&1 && command -v restorecon >/dev/null 2>&1; then
      pattern="$(printf '%s' "$executable" | sed 's/[][\\.^$*+?{}()|]/\\&/g')"
      case "$($SUDO matchpathcon -n "$executable" 2>/dev/null || true)" in
        *:bin_t:*) ;;
        *) $SUDO semanage fcontext -a -f f -t bin_t "$pattern" || return 1 ;;
      esac
      $SUDO restorecon -- "$executable" || return 1
    else
      # Minimal offline installations may lack policycoreutils-python-utils.
      $SUDO chcon -t bin_t -- "$executable" || return 1
    fi
    case "$($SUDO stat -c %C -- "$executable")" in
      *:bin_t:*) ;;
      *) return 1 ;;
    esac
  done
}
`
}
