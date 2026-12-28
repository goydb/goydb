package storage

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"

	"github.com/goydb/goydb/internal/adapter/index"
	"github.com/goydb/goydb/internal/datadir"
	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

type Database struct {
	name        string
	databaseDir datadir.Dir
	db          port.DatabaseEngine

	// writeMu serializes write transactions. The engines collect the writes of
	// a transaction and apply them after its function returned, so without the
	// lock two transactions could validate against the same state and overwrite
	// each other.
	writeMu sync.Mutex

	listener sync.Map

	// indices is never modified in place but replaced (see setIndex), so that
	// the map returned by Indices can be used without holding indicesMu.
	indicesMu       sync.RWMutex
	indices         map[string]port.DocumentIndex
	viewEngines     map[string]port.ViewServerBuilder
	filterEngines   map[string]port.FilterServerBuilder
	reducerEngines  map[string]port.ReducerServerBuilder
	validateEngines map[string]port.ValidateServerBuilder
	updateEngines   map[string]port.UpdateServerBuilder
	logger          port.Logger
}

func (d *Database) ChangesIndex() port.DocumentIndex {
	return d.Indices()[index.ChangesIndexName]
}

// Indices returns the current indices, the returned map must not be modified.
func (d *Database) Indices() map[string]port.DocumentIndex {
	d.indicesMu.RLock()
	defer d.indicesMu.RUnlock()
	return d.indices
}

func (d *Database) setIndex(name string, idx port.DocumentIndex) {
	d.indicesMu.Lock()
	defer d.indicesMu.Unlock()
	indices := maps.Clone(d.indices)
	indices[name] = idx
	d.indices = indices
}

func (d *Database) Name() string {
	return d.name
}

func (d *Database) String() string {
	stats, err := d.db.Stats()
	if err == nil {
		return fmt.Sprintf("<Database name=%q stats=%+v>", d.name, stats)
	}

	return fmt.Sprintf("<Database name=%q stats=%v>", d.name, err)
}

func (d *Database) Stats(ctx context.Context) (stats model.DatabaseStats, err error) {
	return d.db.Stats()
}

func (d *Database) Compact(ctx context.Context) error {
	if err := d.compactDocuments(ctx); err != nil {
		return err
	}
	return d.db.Compact()
}

func (d *Database) Sync(ctx context.Context) error {
	return d.db.Sync()
}

func (d *Database) Sequence(ctx context.Context) (string, error) {
	var seq uint64
	err := d.rawTx(func(tx *Transaction) error {
		seq = tx.Sequence(model.DocsBucket)
		return nil
	})
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(seq, 10), nil
}

func (d *Database) ViewEngine(name string) port.ViewServerBuilder {
	return d.viewEngines[name]
}

func (d *Database) FilterEngine(name string) port.FilterServerBuilder {
	return d.filterEngines[name]
}

func (d *Database) ReducerEngine(name string) port.ReducerServerBuilder {
	return d.reducerEngines[name]
}

func (d *Database) ValidateEngine(name string) port.ValidateServerBuilder {
	return d.validateEngines[name]
}

func (d *Database) UpdateEngine(name string) port.UpdateServerBuilder {
	return d.updateEngines[name]
}

func (s *Storage) CreateDatabase(ctx context.Context, name string, args ...map[string]string) (port.Database, error) {
	// Separators would allow to escape the storage directory. Files with a dot
	// are not recognized as databases when the storage is opened again.
	if name == "" || strings.ContainsAny(name, "./\\\x00") {
		return nil, fmt.Errorf("%w: %q", ErrInvalidDatabaseName, name)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Opening the files of an open database again would block forever.
	if _, ok := s.dbs[name]; ok {
		return nil, fmt.Errorf("%w: %q", ErrDatabaseExists, name)
	}

	var opts map[string]string
	if len(args) > 0 {
		opts = args[0]
	}
	engineName := opts["engine"]
	if engineName == "" {
		engineName = s.defaultEngine
	}
	factory, ok := s.engines[engineName]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownEngine, engineName)
	}

	databaseDir, err := s.dir().Sub(name + ".d")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidDatabaseName, err)
	}
	databasePath, err := s.dir().Path(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidDatabaseName, err)
	}

	s.logger.Debugf(ctx, "opening database", "engine", engineName)
	db, err := factory(databasePath)
	if err != nil {
		return nil, err
	}
	s.logger.Debugf(ctx, "database opened")

	database := &Database{
		name:        name,
		databaseDir: databaseDir,
		db:          db,
		indices: map[string]port.DocumentIndex{
			index.ChangesIndexName: index.NewChangesIndex(),
			index.DeletedIndexName: index.NewDeletedIndex(),
		},
		viewEngines:     s.viewEngines,
		filterEngines:   s.filterEngines,
		reducerEngines:  s.reducerEngines,
		validateEngines: s.validateEngines,
		updateEngines:   s.updateEngines,
		logger:          s.logger.With("database", name),
	}
	// create all required database Indices
	database.logger.Debugf(ctx, "building indices")
	err = database.rawTx(func(tx *Transaction) error {
		tx.EnsureBucket(model.DocsBucket)
		tx.EnsureBucket(model.AttRefsBucket)
		tx.EnsureBucket(model.DocLeavesBucket)
		tx.EnsureBucket(model.MetaBucket)
		tx.EnsureBucket(internalDocsBucket)

		err := database.BuildIndices(ctx, tx, false)
		if err != nil {
			return err
		}

		for _, index := range database.Indices() {
			database.logger.Debugf(ctx, "ensuring index", "index", fmt.Sprintf("%v", index))
			err := index.Ensure(ctx, tx)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	// Migrate attachment storage from per-document paths to content-addressed
	// paths.  No-op for new databases or already-migrated ones.
	if err := database.migrateAttachments(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}

	s.dbs[name] = database

	return database, nil
}

func (s *Storage) DeleteDatabase(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if db, ok := s.dbs[name]; ok {
		if err := db.db.Delete(); err != nil {
			return err
		}

		if err := s.dir().RemoveAll(name + ".d"); err != nil {
			return err
		}

		delete(s.dbs, name)
		return nil
	}

	if b, ok := s.brokenDBs[name]; ok {
		// No live engine handle exists for a database that never opened
		// successfully, so remove its on-disk files directly by name
		// instead of going through the (nonexistent) engine. Covers the
		// main file plus any sidecar files sharing its prefix (e.g. a
		// SQLite engine's -wal/-shm/-journal files).
		entries, err := s.dir().ReadDir()
		if err != nil {
			return err
		}
		for _, e := range entries {
			n := e.Name()
			if n == b.fileName || strings.HasPrefix(n, b.fileName+"-") {
				if err := s.dir().RemoveAll(n); err != nil {
					return err
				}
			}
		}
		if err := s.dir().RemoveAll(name + ".d"); err != nil {
			return err
		}

		delete(s.brokenDBs, name)
		return nil
	}

	return fmt.Errorf("%w: %q", ErrUnknownDatabase, name)
}

func (s *Storage) Databases(ctx context.Context) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	names := make([]string, 0, len(s.dbs)+len(s.brokenDBs))
	for name := range s.dbs {
		names = append(names, name)
	}
	for name := range s.brokenDBs {
		names = append(names, name)
	}

	return names, nil
}

func (s *Storage) Database(ctx context.Context, name string) (port.Database, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if db, ok := s.dbs[name]; ok {
		return db, nil
	}

	if b, ok := s.brokenDBs[name]; ok {
		return nil, fmt.Errorf("%w: %q: %w", ErrDatabaseUnavailable, name, b.err)
	}

	return nil, fmt.Errorf("database %q not found", name)
}
