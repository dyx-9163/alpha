package nodereplace

import (
	"context"
	"strconv"

	"aifar-deployment/backend/internal/apps/mysql"
	"aifar-deployment/backend/internal/installer/installerkit"
)

func (work replacement) mysql(ctx context.Context, phase string, log installerkit.Logger) error {
	p := work.plan
	routeEndpoints := make([]string, 0, len(p.routers))
	for _, router := range p.routers {
		routeEndpoints = append(routeEndpoints, router.text("endpoint"))
	}
	return mysql.NewService(work.data, work.remote).ReplaceSecondary(ctx, p.mysqlMember(p.mysql.old),
		[2]mysql.ReplacementMember{p.mysqlMember(p.mysql.retained[0]), p.mysqlMember(p.mysql.retained[1])},
		p.target, work.mysqlBundle, routeEndpoints, phase, log)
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
	}
	if err := work.mysql(ctx, "finish", log); err != nil {
		return errMySQL
	}
	return work.stopOld(ctx, "aifar-mysql", "aifar-mysql-"+strconv.Itoa(port))
}
