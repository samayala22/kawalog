// Rows of the tables grids and cases. Each function takes one connection of the pool and gives it back before
// returning, so none is held while the server talks to S4.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"kawalog/api"
)

//go:embed schema.sql
var schema string

const gridColumns = "name, bc_file, sha256, bytes, nnodes, ncells"
const caseColumns = "id, campaign, label, grid, flow_from, commit, patched, input, metrics, system, status, " +
	"started_at, finished_at, extract(epoch from finished_at - started_at)::bigint as wall_seconds, " +
	"uploaded, bytes, stored_bytes"

type database struct {
	pool *pgxpool.Pool
}

// openDatabase reads the standard variables of Postgres (PGHOST, PGPORT, PGDATABASE, PGUSER, PGPASSWORD, PGSSLMODE),
// which pg_dump reads as well.
func openDatabase(ctx context.Context) (*database, error) {
	c, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, err
	}
	c.MaxConns = 4 // the role is limited to 5: one is left for backups
	c.AfterConnect = useUTC
	pool, err := pgxpool.NewWithConfig(ctx, c)
	if err != nil {
		return nil, err
	}
	return &database{pool: pool}, pool.Ping(ctx)
}

// useUTC makes pgx return the times in UTC instead of the time zone of the machine.
func useUTC(ctx context.Context, c *pgx.Conn) error {
	c.TypeMap().RegisterType(&pgtype.Type{
		Name:  "timestamptz",
		OID:   pgtype.TimestamptzOID,
		Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC},
	})
	return nil
}

func (d *database) createTables(ctx context.Context) error {
	_, err := d.pool.Exec(ctx, schema)
	return err
}

// foreignKey tells whether an error comes from a foreign key: the row refers to a missing one, or is used by another.
func foreignKey(err error) bool {
	var e *pgconn.PgError
	return errors.As(err, &e) && e.Code == "23503"
}

func (d *database) grids(ctx context.Context) ([]api.Grid, error) {
	rows, _ := d.pool.Query(ctx, "select "+gridColumns+" from grids order by name")
	return pgx.CollectRows(rows, pgx.RowToStructByName[api.Grid])
}

// grid returns pgx.ErrNoRows if there is none.
func (d *database) grid(ctx context.Context, name string) (api.Grid, error) {
	rows, _ := d.pool.Query(ctx, "select "+gridColumns+" from grids where name = $1", name)
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[api.Grid])
}

// insertGrid returns pgx.ErrNoRows if the grid exists.
func (d *database) insertGrid(ctx context.Context, g api.Grid) (api.Grid, error) {
	rows, _ := d.pool.Query(ctx, "insert into grids (name, bc_file, sha256, bytes, nnodes, ncells) "+
		"values ($1, $2, $3, $4, $5, $6) on conflict (name) do nothing returning "+gridColumns,
		g.Name, g.BcFile, g.Sha256, g.Bytes, g.Nnodes, g.Ncells)
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[api.Grid])
}

// deleteGrid tells whether there was a row.
func (d *database) deleteGrid(ctx context.Context, name string) (bool, error) {
	r, err := d.pool.Exec(ctx, "delete from grids where name = $1", name)
	return r.RowsAffected() > 0, err
}

// caseFilter selects cases. Empty fields select all.
type caseFilter struct {
	Campaign   string `query:"campaign" doc:"exact campaign"`
	Grid       string `query:"grid" doc:"exact name of the grid"`
	Status     string `query:"status" enum:"converged,max_iterations,stopped" doc:"how the run ended"`
	Commit     string `query:"commit" pattern:"^[0-9a-f]{4,40}$" doc:"commit of the solver, or its first digits"`
	Label      string `query:"label" doc:"part of the label, in upper or lower case"`
	Input      string `query:"input" doc:"JSON that input must contain: {\"solver_parameters\":{\"gcr_max_projections\":50}}"`
	Incomplete bool   `query:"incomplete" doc:"only the cases whose first push is not finished"`
	Limit      int    `query:"limit" default:"50" minimum:"1" maximum:"1000" doc:"number of cases"`
	Before     int64  `query:"before" minimum:"1" doc:"only the cases below this id, for the next page"`
}

// cases returns the latest cases first.
func (d *database) cases(ctx context.Context, f caseFilter) ([]api.Case, error) {
	rows, _ := d.pool.Query(ctx, "select "+caseColumns+" from cases where "+
		"($1::text = '' or campaign = $1) and "+
		"($2::text = '' or grid = $2) and "+
		"($3::text = '' or status = $3) and "+
		"($4::text = '' or starts_with(commit, $4)) and "+
		"($5::text = '' or strpos(lower(label), lower($5)) > 0) and "+
		"($6::text = '' or input @> $6::jsonb) and "+
		"(not $7::boolean or not uploaded) and "+
		"($8::bigint = 0 or id < $8) "+
		"order by id desc limit $9",
		f.Campaign, f.Grid, f.Status, f.Commit, f.Label, f.Input, f.Incomplete, f.Before, f.Limit)
	return pgx.CollectRows(rows, pgx.RowToStructByName[api.Case])
}

// caseByID returns pgx.ErrNoRows if there is none.
func (d *database) caseByID(ctx context.Context, id int64) (api.Case, error) {
	rows, _ := d.pool.Query(ctx, "select "+caseColumns+" from cases where id = $1", id)
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[api.Case])
}

func (d *database) insertCase(ctx context.Context, r api.CaseRow) (int64, error) {
	metrics := r.Metrics
	if metrics == nil {
		metrics = map[string]any{}
	}
	var id int64
	err := d.pool.QueryRow(ctx, "insert into cases (campaign, label, grid, flow_from, commit, patched, "+
		"input, metrics, system, status, started_at, finished_at) "+
		"values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) returning id",
		r.Campaign, r.Label, r.Grid, r.FlowFrom, r.Commit, r.Patched,
		r.Input, metrics, r.System, r.Status, r.StartedAt, r.FinishedAt).Scan(&id)
	return id, err
}

// editCase returns pgx.ErrNoRows if there is none.
func (d *database) editCase(ctx context.Context, id int64, e api.CaseEdit) (api.Case, error) {
	rows, _ := d.pool.Query(ctx, "update cases set campaign = coalesce($2, campaign), label = coalesce($3, label) "+
		"where id = $1 returning "+caseColumns, id, e.Campaign, e.Label)
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[api.Case])
}

// setUploaded records a finished push and the size of all files of the case. It returns pgx.ErrNoRows if there is no
// such case.
func (d *database) setUploaded(ctx context.Context, id, bytes, storedBytes int64) (api.Case, error) {
	rows, _ := d.pool.Query(ctx, "update cases set uploaded = true, bytes = $2, stored_bytes = $3 "+
		"where id = $1 returning "+caseColumns, id, bytes, storedBytes)
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[api.Case])
}

// deleteCase tells whether there was a row.
func (d *database) deleteCase(ctx context.Context, id int64) (bool, error) {
	r, err := d.pool.Exec(ctx, "delete from cases where id = $1", id)
	return r.RowsAffected() > 0, err
}

// refusedByPostgres describes the error of a value that Postgres does not accept, such as a zero character in a text.
func refusedByPostgres(err error) string {
	var e *pgconn.PgError
	if errors.As(err, &e) && (e.Code[:2] == "22" || e.Code[:2] == "23") {
		return fmt.Sprintf("refused by the database: %s", e.Message)
	}
	return ""
}
