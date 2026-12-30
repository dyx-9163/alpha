package nodereplace

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/installer/installerkit"
	"aifar-deployment/backend/internal/store"
)

var errConfig = errors.New("servers.replace.configFailed")

type inheritance struct {
	mysql, redis, sentinel settings
	lang                   string
	log                    installerkit.Logger
}

func (w replacement) readSettings(ctx context.Context, s store.Server, app, rel string, optional bool) (string, error) {
	file := path.Join(installerkit.InstallRoot(s.DeployDir, app), rel)
	cmd := `set -eu
file=` + quote(file) + `
sudo=
if [ "$(id -u)" != 0 ]; then sudo="sudo -n"; fi
$sudo test ! -L "$file"
`
	if optional {
		cmd += `if $sudo test ! -e "$file"; then exit 0; fi
`
	}
	cmd += `$sudo test -f "$file"
test "$($sudo stat -c %s -- "$file")" -le 1048576
$sudo cat -- "$file"`
	out, err := w.run(ctx, s, cmd, errConfig)
	if err != nil || len(out) > 1048576 || strings.IndexByte(out, 0) >= 0 || (!optional && strings.TrimSpace(out) == "") {
		return "", errConfig
	}
	return out, nil
}

func (w replacement) tuning(ctx context.Context, s store.Server, app string) (settings, error) {
	switch app {
	case "mysql":
		raw, err := w.readSettings(ctx, s, app, "conf/my.cnf", false)
		if err != nil {
			return nil, err
		}
		cfg, err := parseMySQL(raw)
		if err != nil {
			return nil, err
		}
		persisted, err := w.readSettings(ctx, s, app, "data/mysqld-auto.cnf", true)
		if err != nil || cfg.persisted(persisted) != nil {
			return nil, errConfig
		}
		return cfg, nil
	case "redis":
		raw, err := w.readSettings(ctx, s, app, "conf/redis.conf", false)
		if err != nil {
			return nil, err
		}
		return parseRedis(raw)
	default:
		raw, err := w.readSettings(ctx, s, "redis", "conf/sentinel.conf", false)
		if err != nil {
			return nil, err
		}
		return parseSentinel(raw, w.plan.redis.old.text("masterName"))
	}
}

func (w *replacement) collectSettings(ctx context.Context) error {
	for _, item := range []struct {
		name   string
		values *settings
	}{{"mysql", &w.config.mysql}, {"redis", &w.config.redis}, {"sentinel", &w.config.sentinel}} {
		cfg, err := w.tuning(ctx, w.plan.source, item.name)
		if err != nil {
			return w.mismatch(item.name, map[string]string{"mysql": "my.cnf / mysqld-auto.cnf", "redis": "redis.conf", "sentinel": "sentinel.conf"}[item.name])
		}
		*item.values = cfg
		w.config.log.Info("%s", i18n.Text(w.config.lang, "servers.replace.configPlan", item.name, len(cfg)))
	}
	w.config.log.Info("%s", i18n.Text(w.config.lang, "servers.replace.configNacos"))
	return nil
}

func (w replacement) mismatch(app, keys string) error {
	w.config.log.Error("%s", i18n.Text(w.config.lang, "servers.replace.configDiff", app, keys))
	return errConfig
}

// Recheck the source as well: a concurrent edit must not be hidden by
// comparing two copies of the original plan. Never log configuration values.
func (w replacement) verifyConfig(ctx context.Context, app string) error {
	for _, s := range []store.Server{w.plan.source, w.plan.target} {
		if app == "nacos" {
			props, err := w.readSettings(ctx, s, app, "nacos/conf/application.properties", false)
			if s.ID == w.plan.source.ID {
				props = portableProperties(props)
			}
			if err != nil || props != string(w.properties) {
				return w.mismatch(app, "application.properties")
			}
			jvm, err := w.nacosMemory(ctx, s)
			if err != nil || jvm != w.nacosJVM {
				return w.mismatch(app, "JVM_XMS/JVM_XMX/JVM_XMN")
			}
			continue
		}
		expect := map[string]settings{"mysql": w.config.mysql, "redis": w.config.redis, "sentinel": w.config.sentinel}[app]
		got, err := w.tuning(ctx, s, app)
		if err != nil {
			return w.mismatch(app, "")
		}
		changed := expect.diff(got)
		if s.ID == w.plan.source.ID {
			for k := range got {
				if _, ok := expect[k]; !ok {
					changed = append(changed, k)
				}
			}
		}
		if len(changed) > 0 {
			return w.mismatch(app, strings.Join(changed, ", "))
		}
	}
	w.config.log.Info("%s", i18n.Text(w.config.lang, "servers.replace.configOK", app))
	return nil
}

// The target is still a fresh standalone install. Transfer the merged file
// over stdin, never as shell source. Reject concurrent edits and preserve
// mode, ownership and SELinux labels. Redis restarts in ConfigureSentinelNode.
func (w replacement) applySettings(ctx context.Context, app string) error {
	s := w.plan.target
	rel, cfg := "conf/redis.conf", w.config.redis
	if app == "mysql" {
		rel, cfg = "conf/my.cnf", w.config.mysql
	}
	raw, err := w.readSettings(ctx, s, app, rel, false)
	if err != nil {
		return w.mismatch(app, rel)
	}
	merged, keys, err := cfg.merge(app, raw)
	if err != nil {
		return w.mismatch(app, rel)
	}
	w.config.log.Info("%s", i18n.Text(w.config.lang, "servers.replace.configPatch", app, len(keys), strings.Join(keys, ", ")))
	if len(keys) == 0 {
		return nil
	}
	root := installerkit.InstallRoot(s.DeployDir, app)
	cmd := `set -eu
file=` + quote(path.Join(root, rel)) + `
sudo=
if [ "$(id -u)" != 0 ]; then sudo="sudo -n"; fi
$sudo test -f "$file"
$sudo test ! -L "$file"
tmp="$($sudo mktemp "$file.new.XXXXXX")"
trap '$sudo rm -f -- "$tmp"' EXIT
$sudo tee "$tmp" >/dev/null
test "$($sudo sha256sum "$tmp" | cut -d' ' -f1)" = ` + fmt.Sprintf("%x", sha256.Sum256([]byte(merged))) + `
$sudo chown --reference="$file" "$tmp"
$sudo chmod --reference="$file" "$tmp"
if command -v selinuxenabled >/dev/null && selinuxenabled; then $sudo chcon --reference="$file" "$tmp"; fi
test "$($sudo sha256sum "$file" | cut -d' ' -f1)" = ` + fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) + `
`
	if app == "mysql" {
		cmd += `base=` + quote(path.Join(root, "mysql")) + `
$sudo env LD_LIBRARY_PATH="$base/lib" "$base/bin/mysqld" --defaults-file="$tmp" --validate-config --user=aifar-mysql >/dev/null 2>&1
backup="$($sudo mktemp "$file.orig.XXXXXX")"
$sudo cp -p -- "$file" "$backup"
$sudo mv -fT -- "$tmp" "$file"
if ! $sudo systemctl restart aifar-mysql || ! timeout 60 sh -c 'until "$1/bin/mysqladmin" --no-defaults --protocol=socket --socket="$2" ping >/dev/null 2>&1; do sleep 1; done' sh "$base" ` + quote(path.Join(root, "run/mysql.sock")) + `; then
 $sudo mv -fT -- "$backup" "$file"
 $sudo systemctl restart aifar-mysql
 exit 1
fi
$sudo rm -f -- "$backup"
`
	} else {
		cmd += `$sudo mv -fT -- "$tmp" "$file"
`
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if _, err := w.remote.RunWithInput(ctx, s, cmd, []byte(merged)); err != nil {
		return w.mismatch(app, rel)
	}
	return nil
}

func (w replacement) configureSentinel(ctx context.Context, port int, master string) error {
	actual, err := w.tuning(ctx, w.plan.target, "sentinel")
	if err != nil {
		return w.mismatch("sentinel", "sentinel.conf")
	}
	keys := w.config.sentinel.diff(actual)
	w.config.log.Info("%s", i18n.Text(w.config.lang, "servers.replace.configPatch", "sentinel", len(keys), strings.Join(keys, ", ")))
	if len(keys) == 0 {
		return nil
	}
	args := []string{"SENTINEL", "SET", master}
	for _, k := range keys {
		args = append(args, k, w.config.sentinel[k])
	}
	result, err := w.redisCLI(ctx, w.plan.target, port, args...)
	if err != nil || result != "OK" {
		return w.mismatch("sentinel", strings.Join(keys, ", "))
	}
	return nil
}
