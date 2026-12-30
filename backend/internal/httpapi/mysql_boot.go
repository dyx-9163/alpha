package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"aifar-deployment/backend/internal/apps/registry"
	"aifar-deployment/backend/internal/store"
)

// StartMySQLOnBoot is opt-in on one Panel host. Resolve current membership
// from the cluster ID, never from a saved list of hosts before a replacement.
func (a *API) StartMySQLOnBoot(ctx context.Context, clusterID string) (string, error) {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	return a.startMySQLOnBoot(ctx, clusterID, func(ctx context.Context, addr string) bool {
		c, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return false
		}
		c.Close()
		return true
	})
}

func (a *API) startMySQLOnBoot(ctx context.Context, clusterID string, ready func(context.Context, string) bool) (string, error) {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return "", nil
	}
	if !validMySQLMaintenanceClusterID(clusterID) {
		return "", errors.New("invalid MySQL boot cluster ID")
	}
	module, ok := a.apps.Get("mysql")
	starter, canStart := module.(registry.ClusterStartModule)
	if !ok || !canStart {
		return "", errors.New("MySQL cluster start unavailable")
	}
	reachable := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if _, err := a.store.GetMySQLOfflineUpgradeCheckpoint(clusterID); !errors.Is(err, sql.ErrNoRows) {
			if err != nil {
				return "", err
			}
			return "", errors.New("MySQL boot blocked by an unfinished offline upgrade")
		}
		all, err := a.store.ListAppInstances()
		if err != nil {
			return "", err
		}
		var instances []store.AppInstance
		var servers []store.Server
		var addresses []string
		seen := map[string]bool{}
		for _, instance := range all {
			if instance.App != "mysql" || mysqlClusterKey(instance) != "id:"+clusterID {
				continue
			}
			if instance.ServerID == "" || seen[instance.ServerID] || appInstanceTopology(instance) != "innodb-cluster" {
				return "", errors.New("invalid MySQL boot cluster membership")
			}
			if code := a.mysqlOrdinaryLifecycleGate(instance); code != "" {
				return "", errors.New(code)
			}
			server, err := a.store.GetServer(instance.ServerID, true)
			if err != nil {
				return "", err
			}
			port := appInstanceMetadataValue(instance, "port")
			if port == "" {
				port = "3306"
			}
			if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
				return "", errors.New("invalid MySQL port")
			}
			addresses = append(addresses, net.JoinHostPort(server.Host, port))
			seen[instance.ServerID] = true
			instances = append(instances, instance)
			servers = append(servers, server)
		}
		if len(instances) != 3 {
			return "", errors.New("MySQL boot requires exactly three registered members")
		}
		// Ports only gate dispatch. The authenticated Shell checks every SQL
		// view and GTID set and runs the AdminAPI dry run before mutation.
		connected := true
		for _, addr := range addresses {
			if !reachable[addr] && !ready(ctx, addr) {
				connected = false
				break
			}
			reachable[addr] = true
		}
		if connected {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			task, code, err := a.queueMySQLClusterStart(ctx, starter, instances, servers, "en", "system:mysql-boot")
			if err != nil {
				return "", fmt.Errorf("queue MySQL boot %s: %w", code, err)
			}
			return task.ID, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}
