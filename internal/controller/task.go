package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

const taskProcessCount = 10

type Task struct {
	Storage port.Storage
	Logger  port.Logger
}

func (c Task) Run(ctx context.Context) {
	t := time.NewTicker(time.Millisecond * 500)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			err := c.ProcessAllTasks(ctx)
			if err != nil {
				c.Logger.Warnf(ctx, "failed processing tasks", "error", err)
			}
		}
	}
}

func (c Task) ProcessAllTasks(ctx context.Context) error {
	dbs, err := c.Storage.Databases(ctx)
	if err != nil {
		return err
	}

	for _, dbName := range dbs {
		db, err := c.Storage.Database(ctx, dbName)
		if err != nil {
			// Deleted in the meantime or broken, that must not keep the
			// remaining databases from being processed.
			c.Logger.Debugf(ctx, "skipping tasks of unavailable database", "database", dbName, "error", err)
			continue
		}

		err = c.ProcessTasksForDatabase(ctx, db)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			c.Logger.Warnf(ctx, "failed processing tasks", "database", dbName, "error", err)
		}
	}

	return nil
}

func (c Task) ProcessTasksForDatabase(ctx context.Context, db port.Database) error {
	for {
		// check if context should be canceled
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		tasks, err := db.GetTasks(ctx, taskProcessCount)
		if err != nil {
			return err
		}
		for _, task := range tasks {
			err := c.ProcessTask(ctx, task)
			if err != nil {
				c.Logger.Warnf(ctx, "failed to process task", "task", task, "error", err)
			}
		}
		err = db.CompleteTasks(ctx, tasks)
		if err != nil {
			return err
		}
		if len(tasks) < taskProcessCount {
			break
		}
	}

	return nil
}

func (c Task) ProcessTask(ctx context.Context, task *model.Task) error {
	db, err := c.Storage.Database(ctx, task.DBName)
	if err != nil {
		return err
	}
	vc := DesignDoc{
		DB: db,
	}

	idx, ok := db.Indices()[task.DesignDocFn]
	if !ok {
		return fmt.Errorf("failed to update index %q doesn't exist", task.DesignDocFn)
	}

	switch task.Action {
	case model.ActionUpdateView, model.ActionUpdateSearch, model.ActionUpdateMango:
		err = vc.Rebuild(ctx, task, idx)
	default:
		err = fmt.Errorf("unknown task action: %d", task.Action)
	}
	if err != nil {
		return err
	}

	return nil
}

// Serve implements supervisor.Service. Run only returns on cancellation.
func (c Task) Serve(ctx context.Context) error {
	c.Run(ctx)
	return ctx.Err()
}
