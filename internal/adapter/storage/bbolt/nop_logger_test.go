package bbolt

import (
	"context"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

type nopLogger struct{}

func (nopLogger) Debugf(context.Context, string, ...interface{}) {}
func (nopLogger) Infof(context.Context, string, ...interface{})  {}
func (nopLogger) Warnf(context.Context, string, ...interface{})  {}
func (nopLogger) Errorf(context.Context, string, ...interface{}) {}
func (l nopLogger) With(...interface{}) port.Logger              { return l }
func (nopLogger) Level() model.LogLevel                          { var l model.LogLevel; return l }
func (nopLogger) SetLevel(model.LogLevel)                        {}
