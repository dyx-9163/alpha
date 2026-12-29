package store

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"
)

// TableUsage counts index pages against their owning table. No column
// contents, filenames or user-supplied SQL leave the store.
type TableUsage struct {
	Name          string `json:"name"`
	Bytes         int64  `json:"bytes"`
	Rows          int64  `json:"rows"`
	Estimated     bool   `json:"estimated"`
	EligibleBytes *int64 `json:"eligibleBytes,omitempty"`
}

type treeSample struct {
	name, table    string
	pages, entries int64
	partial        bool
}

// Do not run aggregate dbstat over the database. Bound each read separately
// so a large B-tree cannot monopolize Panel's single SQLite connection.
const treePageLimit = 512

func (s *Store) sampleTree(ctx context.Context, tree *treeSample) error {
	rows, err := s.db.QueryContext(ctx, `select pagetype,ncell from dbstat where name=? limit ?`, tree.name, treePageLimit+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var cells int64
		if err := rows.Scan(&kind, &cells); err != nil {
			return err
		}
		if tree.pages == treePageLimit {
			tree.partial = true
			break
		}
		tree.pages++
		if kind == "leaf" || tree.name != tree.table {
			tree.entries += cells
		}
	}
	return rows.Err()
}

func (s *Store) TableUsage(ctx context.Context, audit, task, extendedAt time.Time) ([]TableUsage, error) {
	u, err := s.SQLiteUsage(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `select name,tbl_name from sqlite_schema
    where type in ('table','index') and rootpage>0 and tbl_name not glob 'sqlite_*' order by tbl_name,type desc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var trees []treeSample
	for rows.Next() {
		var tree treeSample
		if err := rows.Scan(&tree.name, &tree.table); err != nil {
			return nil, err
		}
		trees = append(trees, tree)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	cursor := RetentionCursor{ExtendedAt: extendedAt, Max: map[string]int64{}}
	var maxTask int64
	if err := s.db.QueryRowContext(ctx, "select coalesce(max(rowid),0) from tasks").Scan(&maxTask); err != nil {
		return nil, err
	}
	cursor.Max["tasks"] = maxTask
	var result []TableUsage
	var weights, eligible []float64
	remaining := u.Pages - u.FreePages - 1
	var totalWeight float64
	for i := range trees {
		tree := &trees[i]
		if err := s.sampleTree(ctx, tree); err != nil {
			return nil, err
		}
		if tree.table == tree.name {
			item := TableUsage{Name: tree.name, Rows: tree.entries}
			cutoff := cursor.cutoff(tree.name, audit, task)
			cleanable := slices.Contains(retentionTables, tree.name) && !cutoff.IsZero()
			fraction := -1.0
			if tree.partial || cleanable && item.Rows > 0 {
				n, f, err := s.sampleRowIDs(ctx, cursor, tree.name, cutoff, cleanable)
				if err != nil {
					return nil, err
				}
				if tree.partial {
					item.Rows = max(n, item.Rows)
				}
				if cleanable {
					fraction = f
				}
			} else if cleanable {
				fraction = 0
			}
			eligible = append(eligible, fraction)
			result = append(result, item)
			weights = append(weights, 0)
		}
		j := len(result) - 1
		item := &result[j]
		remaining -= tree.pages
		item.Bytes += tree.pages * u.PageSize
		if tree.partial {
			item.Estimated = true
			weight := float64(tree.pages) * float64(max(1, item.Rows-tree.entries)) / float64(max(1, tree.entries))
			weights[j] += weight
			totalWeight += weight
		}
	}
	// Distribute only the unmeasured pages, using the sampled pages per row.
	// Sparse rowids and variable payloads make these estimates, never delete plans.
	for i := range result {
		item := &result[i]
		if weights[i] > 0 {
			item.Bytes += int64(math.Round(float64(max(0, remaining))*weights[i]/totalWeight)) * u.PageSize
		}
		if eligible[i] >= 0 {
			bytes := int64(float64(item.Bytes) * eligible[i])
			item.EligibleBytes = &bytes
		}
	}
	slices.SortFunc(result, func(a, b TableUsage) int {
		if a.Bytes > b.Bytes {
			return -1
		}
		if a.Bytes < b.Bytes {
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return result, nil
}

// Probe at most 16 windows of 32 rowids. Use the same timestamps and
// eligibility predicates as actual cleanup. Only the fixed retention list
// enters retentionWindowQuery. Other identifiers come from sqlite_schema.
func (s *Store) sampleRowIDs(ctx context.Context, c RetentionCursor, table string, cutoff time.Time, cleanable bool) (int64, float64, error) {
	quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
	c.Max = map[string]int64{"tasks": c.Max["tasks"]}
	var low, high int64
	if err := s.db.QueryRowContext(ctx, "select (select coalesce(min(rowid),0) from "+quoted+"),(select coalesce(max(rowid),0) from "+quoted+")").Scan(&low, &high); err != nil {
		return 0, 0, err
	}
	span := high - low + 1
	if span <= 0 {
		return 0, 0, nil
	}
	var seen, expired, slots int64
	windows := min(int64(16), (span-1)/32+1)
	for i := int64(0); i < windows; i++ {
		width := min(int64(32), span-slots)
		start := low + slots
		if span > 512 {
			start = low + int64(float64(span-width)*float64(i)/float64(windows-1))
		}
		slots += width
		c.After = start - 1
		c.Max[table] = start + width - 1
		query := "select rowid,null,0 from " + quoted + " where rowid>? and rowid<=? limit ?"
		args := []any{c.After, c.Max[table], width}
		if cleanable {
			query, args = c.retentionWindowQuery(table, int(width))
		}
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return 0, 0, err
		}
		for rows.Next() {
			kind := ""
			if cleanable {
				kind = table
			}
			stamp, ok, err := c.scanCandidate(rows, kind)
			if err != nil {
				rows.Close()
				return 0, 0, err
			}
			seen++
			if ok && retentionExpired(stamp, cutoff) {
				expired++
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return 0, 0, err
		}
		rows.Close()
	}
	return int64(math.Round(float64(span) * float64(seen) / float64(slots))), float64(expired) / float64(max(1, seen)), nil
}
