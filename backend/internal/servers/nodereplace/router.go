package nodereplace

import (
	"context"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"aifar-deployment/backend/internal/apps/mysqlrouter"
	"aifar-deployment/backend/internal/installer/installerkit"
	"aifar-deployment/backend/internal/store"
)

const routerUnit = "aifar-mysql-router"

var routerPortKeys = [...]string{"readWritePort", "readOnlyPort", "xReadWritePort", "xReadOnlyPort"}

type routerMove struct {
	member
	base int
	bind string
}

func (r routerMove) legacyUnit() string { return routerUnit + "-" + strconv.Itoa(r.base) }

func (r routerMove) ports() []int { return []int{r.base, r.base + 1, r.base + 2, r.base + 3} }

type targetService struct {
	app, unit string
	ports     []int
}

func (p Plan) targetServices() []targetService {
	nacosPort := p.nacos.old.port("port", 8848)
	services := []targetService{
		{"mysql", "aifar-mysql", []int{p.mysql.old.port("port", 3306)}},
		{"nacos", "aifar-nacos", []int{nacosPort, p.nacos.old.port("grpcPort", nacosPort+1000), p.nacos.old.port("grpcRaftPort", nacosPort+1001), p.nacos.old.port("raftPort", 7848)}},
		{"redis", "aifar-redis", []int{p.redis.old.port("port", 6379), p.redis.old.port("sentinelPort", 26379)}},
	}
	if p.movingRouter != nil {
		services = append(services, targetService{"mysql-router", routerUnit, p.movingRouter.ports()})
	}
	return services
}

// Only the source Router moves. Retained endpoints are checked but never
// installed, stopped or rewritten. A different cluster must not be re-bound.
func (p *Plan) planRouters(instances []store.AppInstance) error {
	for _, instance := range instances {
		if instance.App != "mysql-router" {
			continue
		}
		router, err := parseMember(instance)
		if err != nil {
			return err
		}
		onSource := instance.ServerID == p.source.ID
		if router.text("clusterId") != p.mysql.old.text("clusterId") {
			if onSource {
				return ErrScope
			}
			continue
		}
		host, port, err := net.SplitHostPort(router.text("endpoint"))
		base, portErr := strconv.Atoi(port)
		if err != nil || portErr != nil || !validHost.MatchString(strings.ToLower(host)) || base < 1 || base > 65535 {
			return ErrScope
		}
		if !onSource {
			if strings.EqualFold(host, p.source.Host) || strings.EqualFold(host, p.target.Host) {
				return ErrScope
			}
			p.routers = append(p.routers, router)
			continue
		}
		if p.movingRouter != nil || instance.Topology != "router" || instance.Version != p.mysql.old.instance.Version ||
			!strings.EqualFold(host, p.source.Host) || base > 65532 || router.meta["installFailed"] == true {
			return ErrScope
		}
		move := &routerMove{member: router, base: base, bind: router.text("bindAddress")}
		if unit := router.text("serviceName"); unit != "" && unit != routerUnit && unit != move.legacyUnit() {
			return ErrScope
		}
		// Panel installs a contiguous set of four ports. Do not silently
		// change a custom layout or broaden a host-specific listener.
		if _, ok := router.meta["basePort"]; ok && router.port("basePort", 0) != base {
			return ErrScope
		}
		for offset, key := range routerPortKeys {
			if _, ok := router.meta[key]; ok && router.port(key, 0) != base+offset {
				return ErrScope
			}
		}
		if strings.EqualFold(move.bind, p.source.Host) {
			move.bind = p.target.Host
		} else if move.bind != "0.0.0.0" {
			return ErrScope
		}
		for _, service := range p.targetServices() {
			for _, port := range service.ports {
				if slices.Contains(move.ports(), port) {
					return ErrScope
				}
			}
		}
		p.movingRouter = move
	}
	slices.SortFunc(p.routers, func(a, b member) int {
		return strings.Compare(a.instance.ID, b.instance.ID)
	})
	return nil
}

// Bootstrap via a retained member, never the secondary about to leave.
func (p Plan) routerBootstrap() (store.Server, member) {
	peer := p.mysql.retained[0]
	primary := p.mysql.old.text("currentPrimaryEndpoint")
	for _, candidate := range p.mysql.retained {
		server := p.servers[candidate.instance.ServerID]
		if net.JoinHostPort(server.Host, strconv.Itoa(candidate.port("port", 3306))) == primary {
			peer = candidate
			break
		}
	}
	return p.servers[peer.instance.ServerID], peer
}

func (work replacement) prepareRouter(ctx context.Context, log installerkit.Logger) error {
	p := work.plan
	router := p.movingRouter
	active, err := work.stage(ctx, "mysql-router", routerUnit, true, router.ports()...)
	if err != nil {
		return err
	}
	if !active {
		bootstrap, peer := p.routerBootstrap()
		cred, err := work.data.GetBoundCredential(peer.instance.ID, "admin", true)
		if err != nil || cred.Kind != "mysql" || cred.Status != "active" {
			return errRouter
		}
		options := mysqlrouter.RouterInstallOptions{
			BasePort: router.base, BindAddress: router.bind,
			BootstrapHost: bootstrap.Host, BootstrapPort: peer.port("port", 3306),
			BootstrapUser: cred.Username, BootstrapPassword: cred.Secret["password"],
		}
		if err := mysqlrouter.NewInstaller(work.remote).InstallReplacement(ctx, p.target, work.mysqlBundle, options, log); err != nil {
			return errRouter
		}
	}
	// systemd may report active before the metadata cache can route SQL.
	return waitReady(ctx, 45*time.Second, errRouter, func(check context.Context) bool {
		return work.mysql(check, "router", log) == nil
	})
}

func (p Plan) routerRecord() member {
	router := p.movingRouter
	bootstrap, peer := p.routerBootstrap()
	endpoint := net.JoinHostPort(bootstrap.Host, strconv.Itoa(peer.port("port", 3306)))
	meta := router.meta
	meta["endpoint"] = net.JoinHostPort(p.target.Host, strconv.Itoa(router.base))
	meta["bindAddress"] = router.bind
	meta["basePort"] = router.base
	meta["serviceName"] = routerUnit
	meta["bootstrapEndpoint"] = endpoint
	meta["clusterEndpoint"] = endpoint
	for offset, key := range routerPortKeys {
		meta[key] = router.base + offset
	}
	delete(meta, "lastCheck")
	delete(meta, "details")
	delete(meta, "currentPrimaryEndpoint")
	return router.member
}
