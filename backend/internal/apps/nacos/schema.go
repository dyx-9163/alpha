package nacos

import (
	"context"
	_ "embed"
	"errors"
	"os"
	"strconv"
	"time"

	"aifar-deployment/backend/internal/installer/installerkit"
	"aifar-deployment/backend/internal/store"
)

//go:embed templates/schema.sh
var schemaScript string

func (i Installer) initializeSchema(ctx context.Context, server store.Server, db DatabaseOptions, archive, deployDir, workDir string) (err error) {
	// Pass connection parameters via a private file, never the SSH command or logs.
	script := "set -eu\nset --"
	for _, v := range []string{archive, deployDir, db.Host, strconv.Itoa(db.Port), db.Name, db.User, db.Password} {
		script += " " + installerkit.ShellQuote(v)
	}
	local, err := installerkit.WriteTempScript("aifar-nacos-schema-*", script+"\n"+schemaScript)
	if err != nil {
		return err
	}
	defer os.Remove(local)
	path := workDir + "/schema.sh"
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_, cleanupErr := i.remote.Run(cleanup, server, "rm -f -- "+installerkit.ShellQuote(path))
		err = errors.Join(err, cleanupErr)
	}()
	if err := i.remote.UploadFile(ctx, server, local, path, 0600); err != nil {
		return err
	}
	_, err = i.remote.Run(ctx, server, "sh "+installerkit.ShellQuote(path))
	return err
}
