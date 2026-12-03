package valkey

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	client "github.com/valkey-io/valkey-go"
)

func (n *Node) CheckKeyspace(ctx context.Context, info map[string]string) (int64, bool, error) {
	total, databases, err := keyspaceDatabases(info)
	prefix := n.config.Valkey.IgnoreKeysPrefix
	if err != nil || total == 0 || prefix == "" {
		return total, total > 0, err
	}

	if n.config.Valkey.WriteTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, n.config.Valkey.WriteTimeout)
		defer cancel()
	}
	var hasUserKeys bool
	err = n.conn.Dedicated(func(conn client.DedicatedClient) error {
		server, err := conn.Do(ctx, conn.B().Info().Section("server").Build()).ToString()
		if err != nil {
			return err
		}
		if !strings.Contains(server, "\r\nrun_id:"+info["run_id"]+"\r\n") {
			return fmt.Errorf("valkey run ID changed during keyspace check")
		}

		if databases[len(databases)-1] != 0 {
			defer func() {
				if conn.Do(ctx, conn.B().Select().Index(0).Build()).Error() != nil {
					conn.Close()
				}
			}()
		}
		for _, db := range databases {
			if db != 0 {
				if err := conn.Do(ctx, conn.B().Select().Index(db).Build()).Error(); err != nil {
					return fmt.Errorf("select DB %d: %w", db, err)
				}
			}
			hasUserKeys, err = scanUserKeys(prefix, func(cursor uint64) (client.ScanEntry, error) {
				return conn.Do(ctx, conn.B().Scan().Cursor(cursor).Count(64).Build()).AsScanEntry()
			})
			if err != nil {
				return fmt.Errorf("scan DB %d: %w", db, err)
			}
			if hasUserKeys {
				break
			}
		}
		return nil
	})
	return total, hasUserKeys, err
}

func scanUserKeys(prefix string, scan func(uint64) (client.ScanEntry, error)) (bool, error) {
	var cursor uint64
	for {
		page, err := scan(cursor)
		if err != nil {
			return false, err
		}
		for _, key := range page.Elements {
			if !strings.HasPrefix(key, prefix) {
				return true, nil
			}
		}
		cursor = page.Cursor
		if cursor == 0 {
			return false, nil
		}
	}
}

func keyspaceDatabases(info map[string]string) (int64, []int64, error) {
	var total int64
	var databases []int64
	for key, value := range info {
		db, ok := strings.CutPrefix(key, "db")
		if !ok || db == "" || strings.Trim(db, "0123456789") != "" {
			continue
		}
		index, err := strconv.ParseInt(db, 10, 64)
		if err != nil {
			return 0, nil, fmt.Errorf("invalid database index %q: %w", db, err)
		}
		var found bool
		for field := range strings.SplitSeq(value, ",") {
			keys, ok := strings.CutPrefix(field, "keys=")
			if !ok {
				continue
			}
			count, err := strconv.ParseInt(keys, 10, 64)
			if err != nil || count < 0 {
				return 0, nil, fmt.Errorf("invalid key count for %s: %q", key, keys)
			}
			if count > 0 {
				databases = append(databases, index)
				total += count
			}
			found = true
			break
		}
		if !found {
			return 0, nil, fmt.Errorf("no keys count in %s: %s", key, value)
		}
	}
	slices.Sort(databases)
	return total, databases, nil
}
