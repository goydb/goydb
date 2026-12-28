package storage

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/goydb/goydb/internal/adapter/index"
	"github.com/goydb/goydb/internal/datadir"
	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

const (
	SearchDir = "search_indices"
	indexExt  = ".bleve"
)

func (d *Database) IndexIterator(ctx context.Context, tx port.EngineReadTransaction, idx port.DocumentIndex) (port.Iterator, error) {
	opts, err := idx.IteratorOptions(ctx)
	if err != nil {
		return nil, err
	}
	return NewIterator(tx, WithOptions(opts)), nil
}

// BuildIndices loads all design documents and builds
// their indices
func (d *Database) BuildIndices(ctx context.Context, tx *Transaction, update bool) error {
	docs, _, err := d.AllDesignDocs(ctx)
	if err != nil {
		return err
	}
	for _, doc := range docs {
		err = d.BuildDesignDocIndices(ctx, tx, doc, update)
		if err != nil {
			return err
		}
	}
	return nil
}

func (d *Database) BuildDesignDocIndices(ctx context.Context, tx *Transaction, doc *model.Document, update bool) error {
	functions := doc.Functions()
	for _, f := range functions {
		err := d.BuildFnIndices(ctx, tx, doc, f, update)
		if err != nil {
			return err
		}
	}

	return nil
}

func (d *Database) BuildFnIndices(ctx context.Context, tx port.EngineWriteTransaction, doc *model.Document, vf *model.Function, update bool) error {
	var err error

	ddfn := vf.DesignDocFn()
	indexName := ddfn.String()

	idx, ok := d.Indices()[indexName]
	if ok {
		// index already exists, check if update is required
		// check if already view index, update source,
		// this is only possible if the function is of the same type
		// if the type is different destroy the index and create it
		// from scratch
		disu, ok := idx.(port.DocumentIndexSourceUpdate)
		if ok && disu.SourceType() == vf.Type {
			// compile the source
			err = disu.UpdateSource(ctx, doc, vf)
			if err != nil {
				return err
			}

			// add all documents
			err = d.UpdateAllDocuments(ctx, tx, ddfn)
		} else { // otherwise remove the old index and create a new view index instead
			err = idx.Remove(ctx, tx)
		}
		if err != nil {
			return err
		}

		return nil
	}

	// index doesn't exist yet
	var disu port.DocumentIndexSourceUpdate
	switch vf.Type {
	case model.ViewFn:
		disu = index.NewViewIndex(ddfn, d.viewEngines, d.logger.With("index", ddfn.String()))
	case model.SearchFn:
		if searchIndexFactory == nil {
			return fmt.Errorf("search index support not compiled in (build with default tags to enable)")
		}
		indexPath, err := d.searchIndexPath(ddfn.String())
		if err != nil {
			return fmt.Errorf("invalid search index name: %w", err)
		}
		disu = searchIndexFactory(ddfn, d.viewEngines, indexPath, d.logger.With("index", ddfn.String()))
	case model.MangoFn:
		disu = index.NewMangoIndex(ddfn, d.logger.With("index", ddfn.String()))
	default:
		return fmt.Errorf("invalid view function type %q for function %q", vf.Type, ddfn.String())
	}

	// Compile the source first. A search index that has been created but isn't
	// registered below would keep its files locked.
	err = disu.UpdateSource(ctx, doc, vf)
	if err != nil {
		return err
	}

	// create new index
	err = disu.Ensure(ctx, tx)
	if err != nil {
		return err
	}

	// add all documents
	if update {
		err = d.UpdateAllDocuments(ctx, tx, ddfn)
		if err != nil {
			return err
		}
	}

	// add new index
	d.setIndex(indexName, disu)

	return nil
}

// UpdateAllDocuments triggers rebuild with all documents
func (d *Database) UpdateAllDocuments(ctx context.Context, tx port.EngineWriteTransaction, ddfn *model.DesignDocFn) error {
	action := model.ActionUpdateView
	switch ddfn.Type {
	case model.SearchFn:
		action = model.ActionUpdateSearch
	case model.MangoFn:
		action = model.ActionUpdateMango
	}
	return d.AddTasksTx(ctx, tx, []*model.Task{
		{
			Action:          action,
			DBName:          d.Name(),
			DesignDocFn:     ddfn.String(),
			ProcessingTotal: 1,
		},
	})
}

func (d *Database) SearchDocuments(ctx context.Context, ddfn *model.DesignDocFn, sq *port.SearchQuery) (*port.SearchResult, error) {
	idx, ok := d.Indices()[ddfn.String()]
	if !ok {
		return nil, ErrNotFound
	}

	si, ok := idx.(port.Searcher)
	if !ok {
		return nil, fmt.Errorf("can't SearchDocuments on non search index: %q", ddfn)
	}

	return si.SearchDocuments(ctx, ddfn, sq)
}

func (d *Database) searchIndexPath(name string) (string, error) {
	return datadir.Dir(filepath.Join(string(d.databaseDir), SearchDir)).Path(name + indexExt)
}
