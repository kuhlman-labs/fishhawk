package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

type scopeWriter interface {
	Create(context.Context, scopeamendment.CreateParams) (*scopeamendment.Amendment, error)
	Decide(context.Context, scopeamendment.DecideParams) (*scopeamendment.Amendment, error)
}

type mintTx interface {
	postgres.Execer
	startCreator
	webhook.StageCreator
	scopeWriter
	Commit(context.Context) error
	Rollback(context.Context) error
}

type pgMintTx struct{ pgx.Tx }

func (tx pgMintTx) CreateRun(ctx context.Context, p run.CreateRunParams) (*run.Run, error) {
	return run.CreateRunTx(ctx, tx.Tx, p)
}

func (tx pgMintTx) CreateStage(ctx context.Context, p run.CreateStageParams) (*run.Stage, error) {
	return run.CreateStageTx(ctx, tx.Tx, p)
}

func (tx pgMintTx) Create(ctx context.Context, p scopeamendment.CreateParams) (*scopeamendment.Amendment, error) {
	return scopeamendment.CreateTx(ctx, tx.Tx, p)
}

func (tx pgMintTx) Decide(ctx context.Context, p scopeamendment.DecideParams) (*scopeamendment.Amendment, error) {
	return scopeamendment.DecideTx(ctx, tx.Tx, p)
}

type runCreationOpener interface {
	BeginRunCreation(context.Context) (pgx.Tx, error)
}

func beginMint(ctx context.Context, runs run.Repository, amendments scopeamendment.Repository) (mintTx, error) {
	// Package-local doubles need the configured outer writers to preserve overrides.
	if b, ok := runs.(interface {
		beginMint(context.Context, run.Repository, scopeamendment.Repository) (mintTx, error)
	}); ok {
		return b.beginMint(ctx, runs, amendments)
	}
	opener, ok := runs.(runCreationOpener)
	if !ok {
		return nil, fmt.Errorf("run repository %T lacks BeginRunCreation", runs)
	}
	tx, err := opener.BeginRunCreation(ctx)
	if err != nil {
		return nil, err
	}
	return pgMintTx{tx}, nil
}

type mintStageError struct{ err error }

func (e *mintStageError) Error() string { return "create stages failed: " + e.err.Error() }
func (e *mintStageError) Unwrap() error { return e.err }

type initialScope func(scopeWriter, *run.Run, []*run.Stage) error

// mintRun only releases rows to completion once the entire save is confirmed.
func (s *Server) mintRun(ctx context.Context, params run.CreateRunParams, defs []spec.Stage, approve initialScope) (*run.Run, []*run.Stage, error) {
	tx, err := beginMint(ctx, s.cfg.RunRepo, s.cfg.ScopeAmendmentRepo)
	if err != nil {
		return nil, nil, fmt.Errorf("create run failed: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := tx.Rollback(cleanup); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			s.cfg.Logger.Warn("run creation rollback failed", "error", err)
		}
	}()
	if err := postgres.SetTenant(ctx, tx, IdentityFrom(ctx).AccountID); err != nil {
		return nil, nil, fmt.Errorf("create run failed: %w", err)
	}
	created, err := insertStart(ctx, tx, params)
	if err != nil {
		return nil, nil, err
	}
	var stages []*run.Stage
	if len(defs) > 0 {
		stages, err = webhook.CreateStagesFromSpec(ctx, tx, created.ID, defs)
		if err != nil {
			return nil, nil, &mintStageError{err}
		}
	}
	if approve != nil {
		if err := approve(tx, created, stages); err != nil {
			return nil, nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("create run failed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		s.cfg.Logger.Warn("could not confirm run save", "run_id", created.ID, "error", err)
		return nil, nil, &RunStartIncompleteError{RunID: created.ID, Err: err}
	}
	return created, stages, nil
}
