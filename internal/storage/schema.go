package storage

const schema = `
CREATE TABLE IF NOT EXISTS jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    task_uuid TEXT UNIQUE NOT NULL,
    dist TEXT NOT NULL DEFAULT '',
    package_name TEXT NOT NULL,
    package_version TEXT NOT NULL,
    maintainer TEXT NOT NULL,
    component TEXT NOT NULL,
    is_experimental BOOLEAN DEFAULT FALSE,
    submitted_at DATETIME NOT NULL,
    state TEXT NOT NULL DEFAULT 'PENDING',
    current_stage TEXT DEFAULT 'build',
    build_state TEXT DEFAULT '',
    repo_state TEXT DEFAULT '',
    package_url TEXT DEFAULT '',
    source_url TEXT DEFAULT '',
    package_branch TEXT DEFAULT '',
    source_branch TEXT DEFAULT '',
    arch TEXT NOT NULL DEFAULT 'amd64',
    submission_id TEXT NOT NULL DEFAULT '',
    force_version BOOLEAN NOT NULL DEFAULT FALSE,
    shared_only BOOLEAN NOT NULL DEFAULT FALSE,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS iso_jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    task_uuid TEXT UNIQUE NOT NULL,
    dist TEXT NOT NULL DEFAULT '',
    repo_url TEXT NOT NULL,
    branch TEXT NOT NULL,
    submitted_at DATETIME NOT NULL,
    state TEXT NOT NULL DEFAULT 'PENDING',
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS import_jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    task_uuid TEXT UNIQUE NOT NULL,
    source_url TEXT NOT NULL,
    dist TEXT NOT NULL,
    target_dist TEXT NOT NULL DEFAULT '',
    packages TEXT NOT NULL,
    component TEXT NOT NULL DEFAULT 'main',
    maintainer TEXT NOT NULL DEFAULT '',
    is_experimental BOOLEAN DEFAULT FALSE,
    submitted_at DATETIME NOT NULL,
    state TEXT NOT NULL DEFAULT 'PENDING',
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_jobs_submitted_at ON jobs(submitted_at DESC);
CREATE INDEX IF NOT EXISTS idx_jobs_task_uuid ON jobs(task_uuid);
CREATE INDEX IF NOT EXISTS idx_iso_jobs_submitted_at ON iso_jobs(submitted_at DESC);
CREATE INDEX IF NOT EXISTS idx_iso_jobs_task_uuid ON iso_jobs(task_uuid);
CREATE INDEX IF NOT EXISTS idx_import_jobs_submitted_at ON import_jobs(submitted_at DESC);
CREATE INDEX IF NOT EXISTS idx_import_jobs_task_uuid ON import_jobs(task_uuid);
`

// columnMigration adds a column to a table created by an earlier version.
type columnMigration struct {
	table      string
	column     string
	definition string
}

// columnMigrations are applied in order, and skipped when the column is
// already present.
var columnMigrations = []columnMigration{
	{table: "import_jobs", column: "maintainer", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "jobs", column: "dist", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "iso_jobs", column: "dist", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "import_jobs", column: "target_dist", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "jobs", column: "arch", definition: "TEXT NOT NULL DEFAULT 'amd64'"},
	{table: "jobs", column: "submission_id", definition: "TEXT NOT NULL DEFAULT ''"},
	{table: "jobs", column: "force_version", definition: "BOOLEAN NOT NULL DEFAULT FALSE"},
	{table: "jobs", column: "shared_only", definition: "BOOLEAN NOT NULL DEFAULT FALSE"},
}
