package nacos

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/installer/installerkit"
	"aifar-deployment/backend/internal/installer/uploadkit"
	"aifar-deployment/backend/internal/store"
)

type Logger = installerkit.Logger
type Remote = installerkit.Remote

type Installer struct {
	remote   Remote
	schema   *schemaInit
	language string
}

// A service install shares one gate across its parallel targets. A failed
// import must fail all targets before any of them starts Nacos.
type schemaInit struct {
	once  sync.Once
	err   error
	admin sync.Once
}

func (s *schemaInit) run(init func() error) error {
	if s == nil {
		return init()
	}
	s.once.Do(func() { s.err = init() })
	return s.err
}

func NewInstaller(remote Remote) Installer {
	return Installer{remote: remote}
}

func (i Installer) Install(ctx context.Context, server store.Server, bundle Bundle, req InstallOptions, nodes []NacosClusterNode, log Logger) error {
	return i.install(ctx, server, bundle, req, nodes, nil, log)
}

func (i Installer) InstallReplacement(ctx context.Context, server store.Server, bundle Bundle, req InstallOptions, nodes []NacosClusterNode, properties []byte, log Logger) error {
	if len(properties) == 0 || !req.Database.Enabled || req.Database.Init {
		return errors.New("replacement requires existing Nacos database settings")
	}
	return i.install(ctx, server, bundle, req, nodes, properties, log)
}

func (i Installer) install(ctx context.Context, server store.Server, bundle Bundle, req InstallOptions, nodes []NacosClusterNode, properties []byte, log Logger) (retErr error) {
	if err := VerifyBundle(bundle); err != nil {
		return err
	}
	if err := req.Validate(); err != nil {
		return err
	}
	deployDir := installerkit.RemoteDeployDir(server.DeployDir)
	workDir := installerkit.WorkDir(deployDir, "nacos", bundle.Version, time.Now())
	installRoot := installerkit.InstallRoot(deployDir, "nacos")
	archiveRemote := workDir + "/" + filepath.Base(bundle.ArchivePath)
	jdkLocal, err := i.jdkForServer(ctx, server, bundle, log)
	if err != nil {
		return err
	}
	jdkRemote := workDir + "/" + filepath.Base(jdkLocal)

	log.Info("prepare Nacos work directory: %s", workDir)
	prepare := "install -d -m 0700 "
	if _, err := i.run(ctx, server, prepare+installerkit.ShellQuote(workDir), log); err != nil {
		return err
	}
	propertiesRemote := ""
	if len(properties) > 0 {
		propertiesLocal, err := installerkit.WriteTempScript("aifar-nacos-properties-*", string(properties))
		if err != nil {
			return errors.New("unable to stage existing Nacos properties")
		}
		defer os.Remove(propertiesLocal)
		propertiesRemote = workDir + "/replacement.properties"
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			if _, err := i.remote.Run(cleanup, server, "rm -f -- "+installerkit.ShellQuote(propertiesRemote)); err != nil {
				retErr = errors.Join(retErr, errors.New("unable to clean staged Nacos properties"))
			}
		}()
		if err := i.remote.UploadFile(ctx, server, propertiesLocal, propertiesRemote, 0600); err != nil {
			return errors.New("unable to upload existing Nacos properties")
		}
	}
	for _, file := range []uploadkit.File{
		{
			LocalPath:      bundle.ArchivePath,
			RemotePath:     archiveRemote,
			LogMessage:     "upload Nacos archive: %s",
			LogArgs:        []any{bundle.ArchivePath},
			FailureMessage: "upload nacos archive failed",
		},
		{
			LocalPath:      jdkLocal,
			RemotePath:     jdkRemote,
			LogMessage:     "upload Nacos JDK archive: %s",
			LogArgs:        []any{jdkLocal},
			FailureMessage: "upload nacos jdk archive failed",
		},
	} {
		if err := uploadkit.Upload(ctx, i.remote, server, file, log); err != nil {
			return err
		}
	}

	if req.Database.Init {
		if err := i.schema.run(func() error {
			return i.initializeSchema(ctx, server, req.Database, archiveRemote, deployDir, workDir)
		}); err != nil {
			return errors.New(i18n.Text(i.language, "nacos.schemaFailed"))
		}
		// Overrides must not import the same schema again.
		req.Database.Init = false
	}
	verifyOnly := false
	if req.Database.Enabled && i.schema != nil && len(properties) == 0 {
		verifyOnly = true
		i.schema.admin.Do(func() { verifyOnly = false })
	}
	script, err := installNacosScript(InstallScriptRequest{
		VerifyOnly:         verifyOnly,
		Version:            bundle.Version,
		Mode:               req.Topology,
		WorkDir:            workDir,
		ArchivePath:        archiveRemote,
		JDKPath:            jdkRemote,
		InstallRoot:        installRoot,
		Port:               req.Port,
		GRPCPort:           req.GRPCPort,
		GRPCRaftPort:       req.GRPCRaftPort,
		RaftPort:           req.RaftPort,
		JVMXMS:             req.JVMXMS,
		JVMXMX:             req.JVMXMX,
		JVMXMN:             req.JVMXMN,
		AdminUser:          req.AdminUser,
		AdminPassword:      req.AdminPassword,
		Database:           req.Database,
		ClusterNodes:       nodes,
		ExistingProperties: propertiesRemote,
	})
	if err != nil {
		return err
	}
	scriptRemote := workDir + "/install-nacos.sh"
	scriptLocal, err := installerkit.WriteTempScript("aifar-nacos-install-*.sh", script)
	if err != nil {
		return err
	}
	defer os.Remove(scriptLocal)
	if err := uploadkit.Upload(ctx, i.remote, server, uploadkit.File{
		LocalPath:      scriptLocal,
		RemotePath:     scriptRemote,
		Mode:           0o700,
		LogMessage:     "upload Nacos installer script",
		FailureMessage: "upload nacos installer script failed",
	}, log); err != nil {
		return err
	}
	log.Info("install Nacos service")
	command := "sh " + installerkit.ShellQuote(scriptRemote)
	if len(properties) > 0 {
		// Startup diagnostics may echo database properties supplied by the source.
		if _, err := i.remote.Run(ctx, server, command); err != nil {
			return errors.New("Nacos replacement installer failed")
		}
	} else {
		if _, err := i.run(ctx, server, command, log); err != nil {
			return err
		}
	}
	log.Info("Nacos %s installed and verified on port %d", bundle.Version, req.Port)
	return nil
}

func (i Installer) Uninstall(ctx context.Context, server store.Server, version string, port int, log Logger) error {
	deployDir := installerkit.RemoteDeployDir(server.DeployDir)
	script, err := uninstallNacosScript(UninstallScriptRequest{
		Version:           version,
		InstallRoot:       installerkit.InstallRoot(deployDir, "nacos"),
		LegacyInstallRoot: installerkit.LegacyInstallRoot(deployDir, "nacos", version),
		Port:              port,
	})
	if err != nil {
		return err
	}
	return i.runInlineScript(ctx, server, "AIFAR_NACOS_UNINSTALL", script, log)
}

func (i Installer) Check(ctx context.Context, server store.Server, port int, log Logger) error {
	deployDir := installerkit.RemoteDeployDir(server.DeployDir)
	script, err := checkNacosScript(CheckScriptRequest{
		InstallRoot: installerkit.InstallRoot(deployDir, "nacos"),
		Port:        port,
	})
	if err != nil {
		return err
	}
	return i.runInlineScript(ctx, server, "AIFAR_NACOS_CHECK", script, log)
}

func (i Installer) jdkForServer(ctx context.Context, server store.Server, bundle Bundle, log Logger) (string, error) {
	result, err := i.run(ctx, server, "uname -m", log)
	if err != nil {
		return "", err
	}
	arch := strings.ToLower(strings.TrimSpace(result.Stdout))
	switch arch {
	case "x86_64", "amd64":
		return bundle.JDKX64Path, nil
	case "aarch64", "arm64":
		return bundle.JDKAarch64Path, nil
	default:
		return "", fmt.Errorf("unsupported Nacos target architecture: %s", arch)
	}
}

func (i Installer) runInlineScript(ctx context.Context, server store.Server, marker, script string, log Logger) error {
	if strings.TrimSpace(marker) == "" {
		return errors.New("inline script marker is required")
	}
	_, err := i.run(ctx, server, "sh -s <<'"+marker+"'\n"+script+"\n"+marker, log)
	return err
}

func (i Installer) run(ctx context.Context, server store.Server, command string, log Logger) (installerkit.CommandResult, error) {
	return installerkit.Run(ctx, i.remote, server, command, log, "nacos remote command failed")
}
