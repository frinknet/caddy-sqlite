package database

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"go.uber.org/zap"
)

type BackupConfig struct {
	Method   string
	Schedule string
	Dir      string
	Retain   int
	Name     string
}

// backupTimeout bounds one scheduled backup. VACUUM INTO needs a read
// transaction and can block on a writer, so an unbounded run would lose its
// cron goroutine permanently.
const backupTimeout = 10 * time.Minute

type BackupScheduler struct {
	cfg BackupConfig
	db  *sql.DB
	log *zap.Logger
	c   *cron.Cron
}

func NewBackupScheduler(cfg BackupConfig, db *sql.DB, log *zap.Logger) (*BackupScheduler, error) {
	if cfg.Method == "" {
		cfg.Method = "vacuum_into"
	}
	if cfg.Method != "vacuum_into" {
		return nil, fmt.Errorf("backup: unsupported method %q (only vacuum_into)", cfg.Method)
	}
	if cfg.Schedule == "" {
		return nil, fmt.Errorf("backup: schedule is required")
	}
	if cfg.Dir == "" {
		return nil, fmt.Errorf("backup: dir is required")
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, err
	}
	c := cron.New(cron.WithParser(cron.NewParser(
		cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor,
	)))
	s := &BackupScheduler{cfg: cfg, db: db, log: log, c: c}
	if _, err := c.AddFunc(cfg.Schedule, s.run); err != nil {
		return nil, fmt.Errorf("backup schedule: %w", err)
	}
	c.Start()
	return s, nil
}

func (s *BackupScheduler) Close() {
	if s.c != nil {
		s.c.Stop()
	}
}

func (s *BackupScheduler) run() {
	// A backup with no deadline loses its cron goroutine for good if VACUUM
	// INTO wedges on a lock, so the scheduled run is bounded.
	ctx, cancel := context.WithTimeout(context.Background(), backupTimeout)
	defer cancel()
	if err := s.RunOnce(ctx); err != nil {
		s.log.Warn("backup failed", zap.Error(err))
	}
}

// RunOnce performs one backup and then prunes older files according to
// retain. It runs on its own connection so a busy pool cannot starve it.
func (s *BackupScheduler) RunOnce(ctx context.Context) error {
	name := s.backupName()
	fsys, fsDir, err := ResolvePath(s.cfg.Dir)
	if err != nil {
		return err
	}
	base := filepath.Join(fsDir, fmt.Sprintf("%s-%s", name, time.Now().Format("20060102-150405.000")))
	file := base + ".db"
	for n := 1; ; n++ {
		if _, err := fs.Stat(fsys, file); os.IsNotExist(err) {
			break
		}
		if err != nil {
			return fmt.Errorf("backup: stat %q: %w", file, err)
		}
		if n > 1000 {
			return fmt.Errorf("backup: no unused filename near %q", base)
		}
		file = fmt.Sprintf("%s-%d.db", base, n)
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("backup: connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "VACUUM INTO ?", file); err != nil {
		return fmt.Errorf("backup: vacuum into %q: %w", file, err)
	}
	s.prune(fsys, fsDir, name)
	return nil
}

func (s *BackupScheduler) backupName() string {
	if s.cfg.Name == "" {
		return "backup"
	}
	return s.cfg.Name
}

func (s *BackupScheduler) prune(fsys fs.FS, fsDir, name string) {
	if s.cfg.Retain <= 0 {
		return
	}
	entries, err := fs.ReadDir(fsys, fsDir)
	if err != nil {
		return
	}
	type backupFile struct {
		path string
		mod  time.Time
	}
	var files []backupFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), name+"-") || !strings.HasSuffix(e.Name(), ".db") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, backupFile{filepath.Join(fsDir, e.Name()), info.ModTime()})
	}
	if len(files) <= s.cfg.Retain {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	for _, f := range files[s.cfg.Retain:] {
		os.Remove(f.path)
	}
}
