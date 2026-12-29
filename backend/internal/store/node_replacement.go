package store

import (
	"database/sql"
	"errors"
	"time"
)

var ErrNodeReplacementConflict = errors.New("node replacement conflicts with an existing replacement")

// CheckNodeReplacement pins incomplete work to the original source and target.
func (s *Store) CheckNodeReplacement(source, target string) error {
	return checkNodeReplacement(s.db, source, target)
}

func checkNodeReplacement(q interface {
	QueryRow(string, ...any) *sql.Row
}, source, target string) error {
	var existingSource, existingTarget string
	var completed bool
	err := q.QueryRow(`select source_id,target_id,completed from node_replacements
		where source_id=? or (completed=0 and (source_id=? or target_id in (?,?)))
		order by source_id=? desc limit 1`, source, target, source, target, source).
		Scan(&existingSource, &existingTarget, &completed)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	case existingSource != source || existingTarget != target || completed:
		return ErrNodeReplacementConflict
	default:
		return nil
	}
}

func (s *Store) ReserveNodeReplacement(source, target string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkNodeReplacement(tx, source, target); err != nil {
		return err
	}
	if _, err := tx.Exec(`insert into node_replacements(source_id,target_id) values (?,?)
		on conflict(source_id) do nothing`, source, target); err != nil {
		return err
	}
	return tx.Commit()
}

type NodeReplacementRecord struct {
	InstanceID       string
	ExpectedServerID string
	ServerID         string
	Metadata         string
	Endpoint         string
}

// CompleteNodeReplacement keeps instance IDs and their credential bindings.
// Remote topology must already have been verified by the worker.
func (s *Store) CompleteNodeReplacement(source, target, mysqlClusterID string, records []NodeReplacementRecord) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	result, err := tx.Exec(`update node_replacements set completed=1 where source_id=? and target_id=? and completed=0`, source, target)
	if err := requireNodeReplacementRow(result, err); err != nil {
		return err
	}
	result, err = tx.Exec(`update app_cluster_members set role='SECONDARY',status='ONLINE',updated_at=?
		where cluster_id=? and server_id=? and instance_id in (select id from app_instances where server_id=? and app='mysql')`,
		now, mysqlClusterID, source, source)
	if err := requireNodeReplacementRow(result, err); err != nil {
		return err
	}
	for _, record := range records {
		if record.ExpectedServerID == record.ServerID {
			// Only the member list changes on retained Nacos nodes. Keep newer observations.
			result, err := tx.Exec(`update app_instances set updated_at=?,
				metadata=json_set(metadata,'$.clusterNodes',json_extract(?,'$.clusterNodes'))
				where id=? and server_id=? and app='nacos'`, now, record.Metadata, record.InstanceID, record.ServerID)
			if err := requireNodeReplacementRow(result, err); err != nil {
				return err
			}
			continue
		}
		if record.ExpectedServerID != source || record.ServerID != target {
			return ErrNodeReplacementConflict
		}
		// Only publish the services verified by the replacement worker. Never
		// inherit the last observation of an intentionally stopped source.
		result, err := tx.Exec(`update app_instances set server_id=?,metadata=?,updated_at=?,status='running'
			where id=? and server_id=? and app in ('mysql','mysql-router','nacos','redis')`,
			target, record.Metadata, now, record.InstanceID, source)
		if err := requireNodeReplacementRow(result, err); err != nil {
			return err
		}
		// Snapshot history sorts local wall times written by UpsertStatusSnapshot.
		if err := publishReplacementHealth(tx, record.InstanceID, now.Local()); err != nil {
			return err
		}
		if _, err := tx.Exec(`update app_cluster_members set server_id=?,updated_at=?,
			metadata=case when ?='' then metadata else json_set(metadata,'$.endpoint',?) end
			where instance_id=? and server_id=?`,
			target, now, record.Endpoint, record.Endpoint, record.InstanceID, source); err != nil {
			return err
		}
		if _, err := tx.Exec(`update credentials set server_id=?,updated_at=?,
			endpoint=case when ?='' then endpoint else ? end
			where app_instance_id=? and server_id=? and id in (
				select credential_id from credential_references where resource_id=? and resource_type='app-instance' and generated=1
			)`, target, now, record.Endpoint, record.Endpoint, record.InstanceID, source, record.InstanceID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Publish the verified owner in the same transaction as the instance move.
// Keep versions increasing so a cached source snapshot cannot win on refresh.
func publishReplacementHealth(tx *sql.Tx, id string, now time.Time) error {
	result, err := tx.Exec(`insert into status_snapshots
		(scope,resource_id,server_id,status,payload,last_error,version,collected_at,updated_at)
		select 'app.instance',id,server_id,status,
			json_object('app',app,'instanceId',id,'serverId',server_id,'version',version,
				'topology',topology,'status',status,'message','','details',json('{}'),'updatedAt',?),
			'',1,?,? from app_instances where id=?
		on conflict(scope,resource_id) do update set
			server_id=excluded.server_id,status=excluded.status,payload=excluded.payload,last_error='',
			version=status_snapshots.version+1,collected_at=excluded.collected_at,updated_at=excluded.updated_at`,
		now.UTC().Format(time.RFC3339Nano), now, now, id)
	if err := requireNodeReplacementRow(result, err); err != nil {
		return err
	}
	_, err = tx.Exec(`insert into status_snapshot_history
		(scope,resource_id,server_id,status,payload,last_error,version,collected_at,created_at)
		select scope,resource_id,server_id,status,payload,last_error,version,collected_at,updated_at
		from status_snapshots where scope='app.instance' and resource_id=?`, id)
	return err
}

func requireNodeReplacementRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return ErrNodeReplacementConflict
	}
	return err
}
