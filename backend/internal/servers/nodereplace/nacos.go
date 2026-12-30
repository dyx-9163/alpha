package nodereplace

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"aifar-deployment/backend/internal/apps/nacos"
	"aifar-deployment/backend/internal/installer/installerkit"
	"aifar-deployment/backend/internal/store"
)

func (work replacement) nacosNodes(includeOld bool) []nacos.NacosClusterNode {
	p := work.plan
	nodes := make([]nacos.NacosClusterNode, 0, 4)
	for _, peer := range p.nacos.retained {
		server := p.servers[peer.instance.ServerID]
		nodes = append(nodes, nacosNode(server, peer.port("port", 8848)))
	}
	nodes = append(nodes, nacosNode(p.target, p.nacos.old.port("port", 8848)))
	if includeOld {
		nodes = append(nodes, nacosNode(p.source, p.nacos.old.port("port", 8848)))
	}
	return nodes
}

func nacosNode(server store.Server, port int) nacos.NacosClusterNode {
	return nacos.NacosClusterNode{ID: server.ID, Name: server.Name, Host: server.Host, Port: port}
}

func nacosConfig(server store.Server, file string) string {
	return path.Join(installerkit.InstallRoot(server.DeployDir, "nacos"), "nacos", "conf", file)
}

func (work replacement) nacosProperties(ctx context.Context) ([]byte, error) {
	p := work.plan
	var source []byte
	for _, server := range append([]store.Server{p.source}, work.nacosRetained()...) {
		output, err := work.readSettings(ctx, server, "nacos", "nacos/conf/application.properties", false)
		if server.ID == p.source.ID {
			output = portableProperties(output)
		}
		if err != nil {
			return nil, err
		}
		if !validNacosProperties(output, p.source.Host, p.nacos.old.text("dbHost"), p.nacos.old.port("dbPort", 3306), p.nacos.old.text("dbName")) {
			return nil, errDatabase
		}
		if server.ID == p.source.ID {
			source = []byte(output)
		}
	}
	return source, nil
}

// Use file-based discovery on the new node; do not pin the old address.
func portableProperties(raw string) string {
	var out strings.Builder
	skip, continued := false, false
	for _, line := range strings.SplitAfter(raw, "\n") {
		text := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if !continued {
			key := strings.TrimSpace(text)
			if i := strings.IndexAny(key, "=: \t"); i >= 0 {
				key = key[:i]
			}
			switch key {
			case "nacos.inetutils.ip-address", "nacos.server.ip", "nacos.member.list", "server.address":
				skip = true
			default:
				skip = false
			}
		}
		if !skip {
			out.WriteString(line)
		}
		continued = (len(text)-len(strings.TrimRight(text, "\\")))%2 == 1
	}
	return out.String()
}

func validNacosProperties(text, oldHost, dbHost string, dbPort int, dbName string) bool {
	values := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if ok {
			values[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	if values["nacos.member.list"] != "" || values["nacos.inetutils.ip-address"] != "" ||
		values["nacos.server.ip"] != "" ||
		(values["nacos.core.member.lookup.type"] != "" && values["nacos.core.member.lookup.type"] != "file") {
		return false
	}
	jdbc := values["db.url.0"]
	parsed, err := url.Parse(strings.TrimPrefix(jdbc, "jdbc:"))
	return err == nil && values["db.num"] == "1" &&
		parsed.Scheme == "mysql" && parsed.User == nil && parsed.Path == "/"+dbName &&
		strings.EqualFold(parsed.Hostname(), dbHost) && !strings.EqualFold(parsed.Hostname(), oldHost) &&
		parsed.Port() == strconv.Itoa(dbPort)
}

func (work replacement) nacosRetained() []store.Server {
	var servers []store.Server
	for _, member := range work.plan.nacos.retained {
		servers = append(servers, work.plan.servers[member.instance.ServerID])
	}
	return servers
}

func nacosAddresses(nodes []nacos.NacosClusterNode) []string {
	addresses := make([]string, 0, len(nodes))
	for _, node := range nodes {
		addresses = append(addresses, net.JoinHostPort(node.Host, strconv.Itoa(node.Port)))
	}
	slices.Sort(addresses)
	return addresses
}

func parseNacosAddresses(config string) []string {
	var addresses []string
	for _, line := range strings.Split(config, "\n") {
		if line, _, _ := strings.Cut(line, "#"); strings.TrimSpace(line) != "" {
			addresses = append(addresses, strings.ToLower(strings.TrimSpace(line)))
		}
	}
	slices.Sort(addresses)
	return addresses
}

func (work replacement) originalNacosNodes() []nacos.NacosClusterNode {
	nodes := work.nacosNodes(true)
	return append(nodes[:2], nodes[3])
}

func (work replacement) checkNacosFiles(ctx context.Context) error {
	p := work.plan
	original, joined, final := nacosAddresses(work.originalNacosNodes()), nacosAddresses(work.nacosNodes(true)), nacosAddresses(work.nacosNodes(false))
	for _, server := range append(work.nacosRetained(), p.source) {
		output, err := work.run(ctx, server, "cat "+quote(nacosConfig(server, "cluster.conf")), errNacos)
		if err != nil {
			return err
		}
		current := parseNacosAddresses(output)
		if !slices.Equal(current, original) && !slices.Equal(current, joined) && !slices.Equal(current, final) {
			return errNacos
		}
	}
	return nil
}

func (work replacement) checkNacosHealth(ctx context.Context) error {
	base := nacosAddresses(work.originalNacosNodes())
	joined := nacosAddresses(work.nacosNodes(true))
	final := nacosAddresses(work.nacosNodes(false))
	for _, peer := range work.plan.nacos.retained {
		server := work.plan.servers[peer.instance.ServerID]
		port := peer.port("port", 8848)
		if !work.nacosMembers(ctx, server, port, work.nacosAccess, base) &&
			!work.nacosMembers(ctx, server, port, work.nacosAccess, joined) &&
			!work.nacosMembers(ctx, server, port, work.nacosAccess, final) {
			return errNacos
		}
	}
	return nil
}

func (work replacement) replaceNacos(ctx context.Context, log installerkit.Logger) error {
	p := work.plan
	old := p.nacos.old
	port := old.port("port", 8848)
	grpc, grpcRaft, raft := old.port("grpcPort", port+1000), old.port("grpcRaftPort", port+1001), old.port("raftPort", 7848)
	active, err := work.stage(ctx, "nacos", "aifar-nacos", true, port, grpc, grpcRaft, raft)
	if err != nil {
		return err
	}
	credential := work.nacosAccess
	finalNodes := work.nacosNodes(false)
	joinedNodes := work.nacosNodes(true)
	retained := work.nacosRetained()
	final, joined := nacosAddresses(finalNodes), nacosAddresses(joinedNodes)
	completing := false
	for i, server := range retained {
		output, err := work.run(ctx, server, "cat "+quote(nacosConfig(server, "cluster.conf")), errNacos)
		if err != nil {
			return err
		}
		addresses := parseNacosAddresses(output)
		if slices.Equal(addresses, final) {
			completing = true
		}
		if !active && !work.nacosMembers(ctx, server, p.nacos.retained[i].port("port", 8848), credential, nacosAddresses(work.originalNacosNodes())) {
			return errNacos
		}
	}
	if !active {
		memory := work.nacosJVM
		options := nacos.InstallOptions{Topology: "cluster", Port: port, GRPCPort: grpc, GRPCRaftPort: grpcRaft, RaftPort: raft,
			JVMXMS: memory[0], JVMXMX: memory[1], JVMXMN: memory[2], AdminUser: "unused", AdminPassword: "unused",
			Database: nacos.DatabaseOptions{Enabled: true, Host: old.text("dbHost"), Port: old.port("dbPort", 3306),
				Name: old.text("dbName"), User: "unused", Password: "unused"},
		}
		if err := nacos.NewInstaller(work.remote).InstallReplacement(ctx, p.target, work.nacosBundle, options, joinedNodes, work.properties, log); err != nil {
			return errNacos
		}
	}
	if err := work.verifyConfig(ctx, "nacos"); err != nil {
		return err
	}
	if !completing {
		for _, server := range append(slices.Clone(retained), p.source) {
			if err := work.writeNacosMembers(ctx, server, joined); err != nil {
				return err
			}
		}
		if err := work.waitNacos(ctx, true); err != nil {
			return err
		}
	}
	for _, server := range append(slices.Clone(retained), p.target) {
		if err := work.writeNacosMembers(ctx, server, final); err != nil {
			return err
		}
	}
	if err := work.waitNacos(ctx, false); err != nil {
		return err
	}
	return work.stopOld(ctx, "aifar-nacos")
}

var nacosMemoryValue = regexp.MustCompile(`^[1-9][0-9]*[kKmMgG]$`)

func (work replacement) nacosMemory(ctx context.Context, server store.Server) ([3]string, error) {
	var memory [3]string
	value, err := work.run(ctx, server, "systemctl show -p Environment --value aifar-nacos", errNacos)
	if err != nil {
		return memory, err
	}
	for _, field := range strings.Fields(value) {
		name, setting, _ := strings.Cut(field, "=")
		index := slices.Index([]string{"JVM_XMS", "JVM_XMX", "JVM_XMN"}, name)
		if index >= 0 && nacosMemoryValue.MatchString(setting) {
			memory[index] = setting
		}
	}
	if slices.Contains(memory[:], "") {
		return memory, errNacos
	}
	return memory, nil
}

func (work replacement) writeNacosMembers(ctx context.Context, server store.Server, addresses []string) error {
	command := `set -eu
sudo=
if [ "$(id -u)" != 0 ]; then sudo="sudo -n"; fi
file=` + quote(nacosConfig(server, "cluster.conf")) + `
test -f "$file" && test ! -L "$file"
tmp="$($sudo mktemp "$file.replace.XXXXXX")"
trap '$sudo rm -f -- "$tmp"' EXIT
$sudo tee "$tmp" >/dev/null
$sudo chown --reference="$file" "$tmp"
$sudo chmod --reference="$file" "$tmp"
$sudo mv -fT -- "$tmp" "$file"
`
	if _, err := work.remote.RunWithInput(ctx, server, command, []byte(strings.Join(addresses, "\n")+"\n")); err != nil {
		return errNacos
	}
	return nil
}

var validNacosToken = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

func (work replacement) nacosMembers(ctx context.Context, server store.Server, port int, credential store.Credential, expected []string) bool {
	base := "http://127.0.0.1:" + strconv.Itoa(port) + "/nacos"
	command := "curl --noproxy '*' -fsS --max-time 5 "
	login := url.Values{"username": {credential.Username}, "password": {credential.Secret["password"]}}.Encode()
	result, err := work.remote.RunWithInput(ctx, server, command+"--data-binary @- "+quote(base+"/v1/auth/users/login"), []byte(login))
	var auth struct{ AccessToken string }
	if err != nil || json.Unmarshal([]byte(result.Stdout), &auth) != nil || !validNacosToken.MatchString(auth.AccessToken) {
		return false
	}
	result, err = work.remote.RunWithInput(ctx, server, command+"--config -",
		[]byte("url = "+strconv.Quote(base+"/v1/core/cluster/nodes?accessToken="+auth.AccessToken)+"\n"))
	if err != nil {
		return false
	}
	return nacosViewMatches(result.Stdout, expected)
}

func nacosViewMatches(body string, expected []string) bool {
	type node struct {
		Address string
		IP      string
		Port    int
		State   string
	}
	var response struct {
		Code int
		Data []node
	}
	if json.Unmarshal([]byte(body), &response) != nil || (response.Code != 0 && response.Code != 200) || len(response.Data) != len(expected) {
		return false
	}
	var addresses []string
	for _, node := range response.Data {
		if node.State != "UP" {
			return false
		}
		if node.Address == "" {
			node.Address = net.JoinHostPort(node.IP, strconv.Itoa(node.Port))
		}
		addresses = append(addresses, strings.ToLower(node.Address))
	}
	slices.Sort(addresses)
	return slices.Equal(addresses, expected)
}

func (work replacement) verifyNacos(ctx context.Context, includeOld bool) error {
	nodes := work.nacosNodes(includeOld)
	expected := nacosAddresses(nodes)
	for _, node := range nodes {
		if !work.nacosMembers(ctx, work.plan.servers[node.ID], node.Port, work.nacosAccess, expected) {
			return errNacos
		}
	}
	return nil
}

func (work replacement) waitNacos(ctx context.Context, includeOld bool) error {
	return waitReady(ctx, 3*time.Minute, errNacos, func(check context.Context) bool {
		return work.verifyNacos(check, includeOld) == nil
	})
}
