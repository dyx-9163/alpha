package nacos

import (
	"bytes"
	_ "embed"
	"text/template"

	"aifar-deployment/backend/internal/installer/installerkit"
	"aifar-deployment/backend/internal/installer/selinux"
)

//go:embed templates/install.sh
var installScriptTemplate string

//go:embed templates/uninstall.sh
var uninstallScriptTemplate string

//go:embed templates/check.sh
var checkScriptTemplate string

//go:embed templates/prepare-db-wait.sh
var prepareDBWait string

var nacosScriptFuncs = template.FuncMap{
	"prepareDBWait": func() string { return prepareDBWait },
	"serviceExecutable": selinux.ServiceExecutable,
	"shq":               installerkit.ShellQuote,
}

type NacosClusterNode struct {
	ID   string
	Name string
	Host string
	Port int
}

type InstallScriptRequest struct {
	VerifyOnly         bool
	Version            string
	Mode               string
	WorkDir            string
	ArchivePath        string
	JDKPath            string
	InstallRoot        string
	Port               int
	GRPCPort           int
	GRPCRaftPort       int
	RaftPort           int
	JVMXMS             string
	JVMXMX             string
	JVMXMN             string
	AdminUser          string
	AdminPassword      string
	Database           DatabaseOptions
	ClusterNodes       []NacosClusterNode
	ExistingProperties string
}

type UninstallScriptRequest struct {
	Version           string
	InstallRoot       string
	LegacyInstallRoot string
	Port              int
}

type CheckScriptRequest struct {
	InstallRoot string
	Port        int
}

func installNacosScript(req InstallScriptRequest) (string, error) {
	if req.ExistingProperties != "" {
		// Replacement must preserve the shared database and authentication.
		// A site install override may initialize them.
		script, err := template.New("nacos-replacement").Funcs(nacosScriptFuncs).Parse(installScriptTemplate)
		if err != nil {
			return "", err
		}
		var output bytes.Buffer
		err = script.Execute(&output, req)
		return output.String(), err
	}
	return installerkit.RenderTemplate("nacos", "install.sh", "nacos-install", installScriptTemplate, nacosScriptFuncs, req)
}

func uninstallNacosScript(req UninstallScriptRequest) (string, error) {
	return installerkit.RenderTemplate("nacos", "uninstall.sh", "nacos-uninstall", uninstallScriptTemplate, nacosScriptFuncs, req)
}

func checkNacosScript(req CheckScriptRequest) (string, error) {
	return installerkit.RenderTemplate("nacos", "check.sh", "nacos-check", checkScriptTemplate, nacosScriptFuncs, req)
}
