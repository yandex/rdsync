package valkey

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

func (n *Node) CheckKeyspace(ctx context.Context, info map[string]string) (int64, bool, error) {
	db := n.config.Valkey.IgnoreKeysDB
	total, keysInDB, err := keyspaceCounts(info, db)
	prefix := n.config.Valkey.IgnoreKeysPrefix
	if err != nil || total == 0 || prefix == "" || total > keysInDB {
		return total, total > 0, err
	}

	if n.config.Valkey.WriteTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, n.config.Valkey.WriteTimeout)
		defer cancel()
	}
	hasUserKeys, err := n.scanUserKeys(ctx, prefix)
	if err != nil {
		return total, false, fmt.Errorf("scan DB %d: %w", db, err)
	}
	server, err := n.conn.Do(ctx, n.conn.B().Info().Section("server").Build()).ToString()
	if err != nil {
		return total, false, fmt.Errorf("read server info during keyspace check: %w", err)
	}
	if !strings.Contains(server, "\r\nrun_id:"+info["run_id"]+"\r\n") {
		return total, false, fmt.Errorf("valkey run ID changed during keyspace check")
	}
	return total, hasUserKeys, nil
}

func (n *Node) scanUserKeys(ctx context.Context, prefix string) (bool, error) {
	var cursor uint64
	for {
		page, err := n.conn.Do(ctx, n.conn.B().Scan().Cursor(cursor).Count(64).Build()).AsScanEntry()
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

func keyspaceCounts(info map[string]string, ignoreKeysDB int) (int64, int64, error) {
	var total, keysInDB int64
	for key, value := range info {
		db, ok := strings.CutPrefix(key, "db")
		if !ok || db == "" || strings.Trim(db, "0123456789") != "" {
			continue
		}
		index, err := strconv.Atoi(db)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid database index %q: %w", db, err)
		}
		var found bool
		for field := range strings.SplitSeq(value, ",") {
			keys, ok := strings.CutPrefix(field, "keys=")
			if !ok {
				continue
			}
			count, err := strconv.ParseInt(keys, 10, 64)
			if err != nil || count < 0 {
				return 0, 0, fmt.Errorf("invalid key count for %s: %q", key, keys)
			}
			total += count
			if index == ignoreKeysDB {
				keysInDB = count
			}
			found = true
			break
		}
		if !found {
			return 0, 0, fmt.Errorf("no keys count in %s: %s", key, value)
		}
	}
	return total, keysInDB, nil
}
