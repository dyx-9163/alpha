package nodereplace

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Only portable, non-executable server settings cross the machine boundary.
// Keep identity, listener, credentials, replication and file locations on the
// installer side. Unknown directives must be reviewed, never silently dropped.
type settings map[string]string

func words(s string) map[string]bool {
	out := map[string]bool{}
	for _, k := range strings.Fields(s) {
		out[k] = true
	}
	return out
}

var mysqlTuning = words(`max_connections max_user_connections max_connect_errors connect_timeout
wait_timeout interactive_timeout net_read_timeout net_write_timeout net_buffer_length
max_allowed_packet back_log thread_cache_size thread_stack open_files_limit table_open_cache
table_definition_cache table_open_cache_instances tmp_table_size max_heap_table_size
sort_buffer_size read_buffer_size read_rnd_buffer_size join_buffer_size bulk_insert_buffer_size
long_query_time slow_query_log log_queries_not_using_indexes min_examined_row_limit
log_output log_error_verbosity log_slow_admin_statements log_throttle_queries_not_using_indexes
general_log log_timestamps event_scheduler sql_mode default_time_zone
character_set_server collation_server default_storage_engine transaction_isolation
group_concat_max_len max_execution_time performance_schema local_infile
binlog_expire_logs_seconds expire_logs_days sync_binlog max_binlog_size binlog_cache_size
max_binlog_cache_size binlog_group_commit_sync_delay binlog_group_commit_sync_no_delay_count
innodb_buffer_pool_size innodb_buffer_pool_instances innodb_buffer_pool_chunk_size
innodb_redo_log_capacity innodb_log_buffer_size innodb_log_file_size innodb_log_files_in_group
innodb_flush_log_at_trx_commit innodb_flush_log_at_timeout innodb_flush_method
innodb_file_per_table innodb_read_io_threads innodb_write_io_threads innodb_io_capacity
innodb_io_capacity_max innodb_lock_wait_timeout innodb_thread_concurrency innodb_print_all_deadlocks
innodb_deadlock_detect innodb_autoinc_lock_mode innodb_change_buffering innodb_adaptive_hash_index
innodb_flush_neighbors innodb_lru_scan_depth innodb_sort_buffer_size innodb_strict_mode
innodb_buffer_pool_dump_at_shutdown innodb_buffer_pool_load_at_startup innodb_purge_threads
innodb_max_dirty_pages_pct innodb_max_dirty_pages_pct_lwm innodb_doublewrite innodb_spin_wait_delay
key_buffer_size myisam_sort_buffer_size temptable_max_ram temptable_max_mmap max_prepared_stmt_count
skip_name_resolve`)
var mysqlLocal = words(`basedir datadir port socket pid_file log_error bind_address report_host report_port
server_id server_uuid clone_valid_donor_list log_bin relay_log relay_log_index log_bin_index relay_log_info_repository
binlog_format binlog_transaction_dependency_tracking log_replica_updates log_slave_updates
gtid_mode enforce_gtid_consistency mysqlx mysqlx_port mysqlx_bind_address mysqlx_socket
secure_file_priv read_only super_read_only user tmpdir log_bin_basename slow_query_log_file
general_log_file plugin_dir mysqlx_ssl_ca mysqlx_ssl_cert mysqlx_ssl_key ssl_ca ssl_cert ssl_key
relay_log_recovery master_info_repository transaction_write_set_extraction binlog_checksum
replica_parallel_type replica_parallel_workers replica_preserve_commit_order slave_parallel_type
slave_parallel_workers slave_preserve_commit_order auto_increment_increment auto_increment_offset`)
var redisTuning = words(`tcp-backlog timeout tcp-keepalive loglevel databases always-show-logo
maxmemory maxmemory-policy maxmemory-samples maxmemory-eviction-tenacity replica-ignore-maxmemory
appendonly appendfsync no-appendfsync-on-rewrite auto-aof-rewrite-percentage auto-aof-rewrite-min-size
aof-load-truncated aof-use-rdb-preamble aof-rewrite-incremental-fsync aof-timestamp-enabled
save stop-writes-on-bgsave-error rdbcompression rdbchecksum rdb-save-incremental-fsync
rdb-del-sync-files maxclients hz dynamic-hz io-threads io-threads-do-reads
activedefrag active-defrag-ignore-bytes active-defrag-threshold-lower active-defrag-threshold-upper
active-defrag-cycle-min active-defrag-cycle-max active-defrag-max-scan-fields
slowlog-log-slower-than slowlog-max-len latency-monitor-threshold latency-tracking
notify-keyspace-events lazyfree-lazy-eviction lazyfree-lazy-expire lazyfree-lazy-server-del
lazyfree-lazy-user-del lazyfree-lazy-user-flush replica-lazy-flush
hash-max-listpack-entries hash-max-listpack-value list-max-listpack-size list-compress-depth
set-max-intset-entries set-max-listpack-entries set-max-listpack-value zset-max-listpack-entries
zset-max-listpack-value stream-node-max-bytes stream-node-max-entries
repl-backlog-size repl-backlog-ttl repl-timeout repl-ping-replica-period repl-diskless-sync
repl-diskless-sync-delay repl-diskless-load repl-disable-tcp-nodelay replica-priority
replica-read-only replica-serve-stale-data min-replicas-to-write min-replicas-max-lag
client-output-buffer-limit client-query-buffer-limit proto-max-bulk-len maxmemory-clients
active-expire-effort lua-time-limit busy-reply-threshold jemalloc-bg-thread`)
var redisLocal = words(`bind port protected-mode requirepass masterauth daemonize supervised
pidfile logfile dir dbfilename appendfilename appenddirname replicaof slaveof
replica-announce-ip replica-announce-port slave-announce-ip slave-announce-port
cluster-announce-ip cluster-announce-port cluster-config-file unixsocket unixsocketperm`)
var scalar = regexp.MustCompile(`^[a-zA-Z0-9_,.:+@%/ -]*$`)

func managedMySQL(key string) bool {
	return mysqlLocal[key] || strings.HasPrefix(strings.TrimPrefix(key, "loose_"), "group_replication_")
}

func parseMySQL(raw string) (settings, error) {
	out := settings{}
	group := ""
	seenServer := false
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "!") {
			return nil, errConfig
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			group = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			seenServer = seenServer || group == "mysqld"
			if group != "mysqld" && group != "client" && group != "mysql" && group != "mysqldump" {
				return nil, errConfig
			}
			continue
		}
		if group == "" {
			return nil, errConfig
		}
		if group != "mysqld" {
			continue
		}
		key, value, hasValue := strings.Cut(line, "=")
		key = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "-", "_")
		if managedMySQL(key) {
			continue
		}
		if !mysqlTuning[key] {
			return nil, errConfig
		}
		if !hasValue {
			value = "ON"
		}
		value, _, _ = strings.Cut(value, "#")
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[0] == value[len(value)-1] {
			value = value[1 : len(value)-1]
		}
		if !scalar.MatchString(value) {
			return nil, errConfig
		}
		out[key] = value
	}
	if !seenServer {
		return nil, errConfig
	}
	return out, nil
}

// SET PERSIST overrides my.cnf. Only read the Value of known tuning keys,
// never transplant mysqld-auto.cnf (it also contains group identity).
func (s settings) persisted(raw string) error {
	if raw == "" {
		return nil
	}
	var root map[string]any
	if json.Unmarshal([]byte(raw), &root) != nil || root["Version"] == nil {
		return errConfig
	}
	var visit func(map[string]any) error
	visit = func(group map[string]any) error {
		for k, v := range group {
			block, ok := v.(map[string]any)
			if !ok {
				continue
			}
			if mysqlTuning[k] {
				val, ok := block["Value"].(string)
				if !ok || !scalar.MatchString(val) {
					return errConfig
				}
				s[k] = val
			} else if _, leaf := block["Value"]; !leaf {
				if err := visit(block); err != nil {
					return err
				}
			} else if !managedMySQL(k) {
				return errConfig
			}
		}
		return nil
	}
	return visit(root)
}

func parseRedis(raw string) (settings, error) {
	out := settings{}
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		key := strings.ToLower(f[0])
		if redisLocal[key] {
			continue
		}
		if !redisTuning[key] || len(f) < 2 {
			return nil, errConfig
		}
		value := strings.Join(f[1:], " ")
		if key == "save" {
			if value == `""` {
				out[key] = value
				continue
			}
			if len(f)%2 != 1 {
				return nil, errConfig
			}
			for _, n := range f[1:] {
				if _, err := strconv.ParseUint(n, 10, 63); err != nil {
					return nil, errConfig
				}
			}
			if old := out[key]; old != "" && old != `""` {
				value = old + " " + value
			}
		} else if key == "client-output-buffer-limit" {
			if len(f) != 5 || !slices.Contains([]string{"normal", "slave", "replica", "pubsub"}, f[1]) || !scalar.MatchString(value) {
				return nil, errConfig
			}
			key += " " + f[1]
			value = strings.Join(f[2:], " ")
		} else if key == "notify-keyspace-events" {
			if !notifyValue.MatchString(value) {
				return nil, errConfig
			}
		} else if len(f) != 2 || !scalar.MatchString(value) {
			return nil, errConfig
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil, errConfig
	}
	return out, nil
}

var notifyValue = regexp.MustCompile(`^("[a-zA-Z0-9$@]*"|[a-zA-Z0-9$@]+)$`)

func parseSentinel(raw, master string) (settings, error) {
	// Sentinel rewrites the file and omits knobs equal to upstream defaults.
	out := settings{"down-after-milliseconds": "30000", "failover-timeout": "180000", "parallel-syncs": "1"}
	monitor := false
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || !strings.EqualFold(f[0], "sentinel") {
			continue
		}
		k := strings.ToLower(f[1])
		if k == "monitor" {
			if len(f) != 6 || f[2] != master || f[5] != "2" || monitor {
				return nil, errConfig
			}
			monitor = true
		}
		if _, ok := out[k]; ok {
			if len(f) != 4 || f[2] != master {
				return nil, errConfig
			}
			n, err := strconv.ParseUint(f[3], 10, 63)
			if err != nil || n == 0 {
				return nil, errConfig
			}
			out[k] = strconv.FormatUint(n, 10)
		}
	}
	if !monitor {
		return nil, errConfig
	}
	return out, nil
}

func (s settings) diff(actual settings) []string {
	var keys []string
	for _, k := range slices.Sorted(maps.Keys(s)) {
		if v, ok := actual[k]; !ok || v != s[k] {
			keys = append(keys, k)
		}
	}
	return keys
}

// Only patch freshly installed target files. Do not copy source comments,
// paths, flags, credentials or other sections.
func (s settings) merge(app, raw string) (string, []string, error) {
	parse := parseRedis
	if app == "mysql" {
		parse = parseMySQL
	}
	current, err := parse(raw)
	if err != nil {
		return "", nil, err
	}
	keys := s.diff(current)
	if len(keys) == 0 {
		return raw, nil, nil
	}
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		f := strings.Fields(line)
		if app == "redis" && len(f) > 1 {
			k := strings.ToLower(f[0])
			if k == "client-output-buffer-limit" {
				k += " " + f[1]
			}
			if slices.Contains(keys, k) {
				continue
			}
		}
		fmt.Fprintln(&b, line)
	}
	if app == "mysql" {
		b.WriteString("\n[mysqld]\n")
	}
	for _, k := range keys {
		if app == "mysql" {
			fmt.Fprintf(&b, "%s=\"%s\"\n", k, s[k])
		} else {
			fmt.Fprintf(&b, "%s %s\n", k, s[k])
		}
	}
	result := b.String()
	check, err := parse(result)
	if err != nil || len(s.diff(check)) != 0 {
		return "", nil, errConfig
	}
	return result, keys, nil
}
