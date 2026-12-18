package cloud

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
)

// RunOfflineCLI executes offline cloud administration subcommands (init, create-admin, status, backup, restore, rotate-key)
// while holding the exclusive service ProcessLock, matching backend/cloud/cli.py.
func RunOfflineCLI(ctx context.Context, cfg Config, args []string, readPassword func() (string, error)) (map[string]any, error) {
	if len(args) == 0 {
		return nil, errors.New("请指定离线维护子命令：init | create-admin | status | backup | restore | rotate-key")
	}
	cmd := args[0]
	subArgs := args[1:]

	lock, err := core.AcquireProcessLock(filepath.Join(cfg.ErasuresDir, "service.lock"), false, time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Release() }()

	if _, err := os.Stat(cfg.KeyFile); err == nil {
		keys, err := core.LoadKeyring(cfg.KeyFile)
		if err != nil {
			return nil, err
		}
		if err := RecoverSwap(cfg, keys); err != nil {
			return nil, err
		}
	}

	store, err := OpenStore(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	if err := store.Initialize(ctx); err != nil {
		return nil, err
	}

	switch cmd {
	case "init", "create-admin":
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		email := fs.String("email", "", "管理员邮箱")
		if err := fs.Parse(subArgs); err != nil {
			return nil, err
		}
		if *email == "" {
			return nil, errors.New("必须提供 --email")
		}
		if cmd == "init" {
			var existing string
			if store.Pool.ReadDB.QueryRowContext(ctx, `SELECT id FROM users LIMIT 1`).Scan(&existing) == nil {
				return nil, errors.New("已有账号，不能再次初始化")
			}
		} else {
			if _, err := os.Stat(cfg.KeyFile); err != nil {
				return nil, errors.New("尚未初始化站点，请先使用 init")
			}
		}
		pw, err := readPassword()
		if err != nil {
			return nil, err
		}
		var keys *core.Keyring
		if _, err := os.Stat(cfg.KeyFile); err == nil {
			keys, err = core.LoadKeyring(cfg.KeyFile)
		} else {
			keys, err = core.CreateKeyring(cfg.KeyFile)
		}
		if err != nil {
			return nil, err
		}
		journal := NewErasureJournal(store, keys)
		if _, err := os.Stat(journal.Path); errors.Is(err, os.ErrNotExist) && cmd == "init" {
			if err := journal.Create(); err != nil {
				return nil, err
			}
		} else {
			if _, err := journal.Verify(); err != nil {
				return nil, err
			}
		}
		if _, err := NewResearchControl(ctx, store, keys); err != nil {
			return nil, err
		}
		uid, err := NewAuth(store, keys).CreateAdmin(ctx, *email, pw)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"admin_id":   uid,
			"site_id":    store.SiteID,
			"public_url": cfg.PublicURL,
		}, nil

	case "status", "backup", "restore", "rotate-key":
		keys, err := core.LoadKeyring(cfg.KeyFile)
		if err != nil {
			return nil, err
		}
		journal := NewErasureJournal(store, keys)
		if _, err := Reconcile(ctx, store, journal); err != nil {
			return nil, err
		}
		ctrl, err := NewResearchControl(ctx, store, keys)
		if err != nil {
			return nil, err
		}
		_ = CleanStaging(store)

		switch cmd {
		case "status":
			var users int
			_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&users)
			erased, err := journal.Verify()
			if err != nil {
				return nil, err
			}
			ver, _ := db.SQLiteVersion(store.Pool.ReadDB)
			return map[string]any{
				"site_id":     store.SiteID,
				"users":       users,
				"erasures":    len(erased),
				"sqlite":      ver,
				"key_version": keys.Active,
			}, nil

		case "backup":
			rec, err := CreateEncryptedBackup(ctx, store, keys, journal, ctrl)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"id":              rec.ID,
				"created_at":      rec.CreatedAt,
				"site_id":         rec.SiteID,
				"sha256":          rec.SHA256,
				"manifest_sha256": rec.ManifestSHA256,
				"size":            rec.Size,
				"key_version":     rec.KeyVersion,
			}, nil

		case "restore":
			fs := flag.NewFlagSet("restore", flag.ContinueOnError)
			ident := fs.String("id", "", "备份 ID")
			identity := fs.String("identity", "", "本地 age 解密身份文件路径")
			if err := fs.Parse(subArgs); err != nil {
				return nil, err
			}
			if *ident == "" || *identity == "" {
				return nil, errors.New("restore 需要 --id 与 --identity 参数")
			}
			res, err := RestoreEncryptedBackup(ctx, store, keys, journal, ctrl, *ident, *identity)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"restored":             res.Restored,
				"restore_point":        res.RestorePoint,
				"erased_users_applied": res.ErasedUsersApplied,
				"reconnect_required":   res.ReconnectRequired,
			}, nil

		case "rotate-key":
			newVer, err := keys.Rotate()
			if err != nil {
				return nil, err
			}
			err = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
				rows, err := tx.QueryContext(ctx, `SELECT id,user_id,envelope_json FROM model_credentials WHERE envelope_json IS NOT NULL`)
				if err != nil {
					return err
				}
				type cred struct{ id, uid, env string }
				var creds []cred
				for rows.Next() {
					var c cred
					if err := rows.Scan(&c.id, &c.uid, &c.env); err != nil {
						_ = rows.Close()
						return err
					}
					creds = append(creds, c)
				}
				_ = rows.Close()
				for _, c := range creds {
					plain, err := keys.Open(c.env, store.SiteID, c.uid, c.id, "model-key")
					if err != nil {
						return err
					}
					sealed, err := keys.Seal(plain, store.SiteID, c.uid, c.id, "model-key")
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `UPDATE model_credentials SET envelope_json=? WHERE id=?`, sealed, c.id); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			vers := make([]int, 0, len(keys.Keys))
			for v := range keys.Keys {
				vers = append(vers, v)
			}
			sort.Ints(vers)
			return map[string]any{
				"active_key_version": newVer,
				"retained_versions":  vers,
			}, nil
		}
	}
	return nil, fmt.Errorf("未知离线维护命令: %s", cmd)
}
