package needstore

import "database/sql"

// The tables an older version keeps its learned memory needs in (see the
// package comment). The statements are what its databases were made with:
// never change them.

// migrations are learned_needs, one row per profile.
var migrations = []func(*sql.Tx) error{
	execMigration(`
CREATE TABLE learned_needs (
  profile    TEXT PRIMARY KEY,
  updated_at INTEGER NOT NULL,
  record     TEXT NOT NULL
);
`),
}

// shapeMigrations are the rows by shape of load and device count.
var shapeMigrations = []func(*sql.Tx) error{
	execMigration(`
CREATE TABLE needs_by_placement (
  shape      TEXT NOT NULL,
  devices    INTEGER NOT NULL,
  profile    TEXT NOT NULL,
  updated_at INTEGER NOT NULL,
  record     TEXT NOT NULL,
  PRIMARY KEY (shape, devices)
);
CREATE TABLE needs_meta (
  key   TEXT PRIMARY KEY,
  value INTEGER NOT NULL
);
`),
}

// hostMigrations are the measured host overheads, one row per shape and node.
var hostMigrations = []func(*sql.Tx) error{
	execMigration(`
CREATE TABLE needs_host_overhead (
  shape        TEXT NOT NULL,
  node         TEXT NOT NULL,
  mib          INTEGER NOT NULL,
  log_host_mib INTEGER NOT NULL,
  measured_at  INTEGER NOT NULL,
  release      TEXT NOT NULL,
  llama_build  TEXT NOT NULL,
  model_bytes  INTEGER NOT NULL,
  profile      TEXT NOT NULL,
  cause        TEXT NOT NULL,
  PRIMARY KEY (shape, node)
);
`),
}

// hostCountMigrations are those by device count; version 1 copies every row
// of needs_host_overhead as the one-device figure, with no readings.
var hostCountMigrations = []func(*sql.Tx) error{
	execMigration(`
CREATE TABLE needs_host_by_count (
  shape        TEXT NOT NULL,
  node         TEXT NOT NULL,
  devices      INTEGER NOT NULL,
  mib          INTEGER NOT NULL,
  log_host_mib INTEGER NOT NULL,
  measured_at  INTEGER NOT NULL,
  release      TEXT NOT NULL,
  llama_build  TEXT NOT NULL,
  model_bytes  INTEGER NOT NULL,
  profile      TEXT NOT NULL,
  cause        TEXT NOT NULL,
  readings     TEXT NOT NULL,
  PRIMARY KEY (shape, node, devices)
);
INSERT INTO needs_host_by_count (shape, node, devices, mib, log_host_mib, measured_at, release, llama_build, model_bytes, profile, cause, readings)
  SELECT shape, node, 1, mib, log_host_mib, measured_at, release, llama_build, model_bytes, profile, cause, '[]' FROM needs_host_overhead;
`),
}

// deviceMigrations are the measured overheads per device.
var deviceMigrations = []func(*sql.Tx) error{
	execMigration(`
CREATE TABLE needs_device_overhead (
  shape        TEXT NOT NULL,
  node         TEXT NOT NULL,
  devices      INTEGER NOT NULL,
  mib          INTEGER NOT NULL,
  log_part_mib INTEGER NOT NULL,
  measured_at  INTEGER NOT NULL,
  release      TEXT NOT NULL,
  llama_build  TEXT NOT NULL,
  model_bytes  INTEGER NOT NULL,
  profile      TEXT NOT NULL,
  cause        TEXT NOT NULL,
  readings     TEXT NOT NULL,
  PRIMARY KEY (shape, node, devices)
);
`),
}

// projectionMigrations are the stored projections and their residuals.
var projectionMigrations = []func(*sql.Tx) error{
	execMigration(`
CREATE TABLE needs_projection (
  key          TEXT PRIMARY KEY,
  shape        TEXT NOT NULL,
  devices      INTEGER NOT NULL,
  doc          TEXT NOT NULL,
  measured_at  INTEGER NOT NULL,
  llama_build  TEXT NOT NULL,
  model_bytes  INTEGER NOT NULL
);
CREATE TABLE needs_projection_residual (
  node         TEXT NOT NULL,
  llama_build  TEXT NOT NULL,
  mib          INTEGER NOT NULL,
  log_part_mib INTEGER NOT NULL,
  measured_at  INTEGER NOT NULL,
  release      TEXT NOT NULL,
  profile      TEXT NOT NULL,
  cause        TEXT NOT NULL,
  readings     TEXT NOT NULL,
  PRIMARY KEY (node, llama_build)
);
`),
	// the placer rewrite: projections are keyed by device kind; the rows
	// keyed by node are not read again
	execMigration(`DELETE FROM needs_projection;`),
}
