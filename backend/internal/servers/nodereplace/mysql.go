package nodereplace

import (
	"context"
	"maps"
	"net"
	"slices"
	"strconv"

	"aifar-deployment/backend/internal/apps/mysql"
	"aifar-deployment/backend/internal/installer/installerkit"
)

func (work replacement) mysql(ctx context.Context, phase string, log installerkit.Logger) error {
	p := work.plan
	var routes mysql.ReplacementRoutes
	routes.TuningKeys = slices.Sorted(maps.Keys(work.config.mysql))
	for _, router := range p.routers {
		routes.Retained = append(routes.Retained, router.text("endpoint"))
	}
	if p.movingRouter != nil && phase != "check" {
		routes.Target = net.JoinHostPort(p.target.Host, strconv.Itoa(p.movingRouter.base))
	}
	return mysql.NewService(work.data, work.remote).ReplaceSecondary(ctx, p.mysqlMember(p.mysql.old),
		[2]mysql.ReplacementMember{p.mysqlMember(p.mysql.retained[0]), p.mysqlMember(p.mysql.retained[1])},
		p.target, work.mysqlBundle, routes, phase, log)
}

func (work replacement) replaceMySQL(ctx context.Context, log installerkit.Logger) error {
	port := work.plan.mysql.old.port("port", 3306)
	active, err := work.stage(ctx, "mysql", "aifar-mysql", true, port)
	if err != nil {
		return err
	}
	if !active {
		if err := work.mysql(ctx, "install", log); err != nil {
			return errMySQL
		}
		if err := work.applySettings(ctx, "mysql"); err != nil {
			return err
		}
	}
	if err := work.verifyConfig(ctx, "mysql"); err != nil {
		return err
	}
	if err := work.mysql(ctx, "finish", log); err != nil {
		return errMySQL
	}
	return work.stopOld(ctx, "aifar-mysql", "aifar-mysql-"+strconv.Itoa(port))
}
