//go:build integration

package db_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	"go.opentelemetry.io/otel"

	"github.com/complytime-labs/crosscodex/internal/testspecs"
	"github.com/complytime-labs/crosscodex/pkg/authn"
	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/db/dbtest"
	"github.com/complytime-labs/crosscodex/pkg/db/migrations"
	"github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

func TestDBIntegrationBDD(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "DB Integration Suite")
}

// Redirect slog output to GinkgoWriter so log noise only appears on failure.
var _ = BeforeEach(func() { DeferCleanup(testspecs.RedirectLogsToGinkgo()) })

// ---------------------------------------------------------------------------
// Package-level state initialised by SynchronizedBeforeSuite
// ---------------------------------------------------------------------------

// suDSN is the superuser connection string.
var suDSN string

// appUserPassword, graphUserPassword and tenantAdminPassword are the role
// passwords for this run, generated on node 1 so no fixed credential lives in
// the repository and parallel nodes never race on ALTER ROLE.
var appUserPassword, graphUserPassword, tenantAdminPassword string

// suiteSetup carries what node 1 provisioned to every parallel node.
type suiteSetup struct {
	DSN                 string `json:"dsn"`
	AppUserPassword     string `json:"app_user_password"`
	GraphUserPassword   string `json:"graph_user_password"`
	TenantAdminPassword string `json:"tenant_admin_password"`
}

// suPool is the superuser pool for test setup operations.
var suPool db.Pool

// suPoolMaxConns caps suPool, so a spec can hold every connection at once.
const suPoolMaxConns = 5

// suPoolBackendPIDs holds every suPool connection at once and returns the
// PostgreSQL backend PID behind each.
func suPoolBackendPIDs(ctx context.Context) map[int]bool {
	txs := make([]db.Transaction, 0, suPoolMaxConns)
	defer func() {
		for _, tx := range txs {
			_ = tx.Rollback()
		}
	}()
	pids := make(map[int]bool, suPoolMaxConns)
	for range suPoolMaxConns {
		tx, err := suPool.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		txs = append(txs, tx)
		var pid int
		Expect(tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid)).To(Succeed())
		pids[pid] = true
	}
	return pids
}

var _ = SynchronizedBeforeSuite(func() []byte {
	// Runs on node 1 only: migrate + set role passwords.
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		Fail("TEST_DATABASE_DSN not set — run: task test:integration")
	}

	ctx := context.Background()

	// Run migrations as superuser.
	migrator, err := db.NewMigrator(dsn)
	Expect(err).NotTo(HaveOccurred(), "failed to create migrator")
	Expect(migrator.Up(ctx)).To(Succeed(), "failed to run migrations")
	Expect(migrator.Close()).To(Succeed(), "failed to close migrator")

	// Set passwords for application roles.
	appPassword, err := dbtest.NewRolePassword()
	Expect(err).NotTo(HaveOccurred(), "generate app_user password")
	graphPassword, err := dbtest.NewRolePassword()
	Expect(err).NotTo(HaveOccurred(), "generate graph_user password")
	adminPassword, err := dbtest.NewRolePassword()
	Expect(err).NotTo(HaveOccurred(), "generate tenant_admin password")
	setup := suiteSetup{DSN: dsn, AppUserPassword: appPassword, GraphUserPassword: graphPassword, TenantAdminPassword: adminPassword}
	Expect(dbtest.SetRolePassword(ctx, dsn, "app_user", setup.AppUserPassword)).To(Succeed(), "failed to set app_user password")
	Expect(dbtest.SetRolePassword(ctx, dsn, "graph_user", setup.GraphUserPassword)).To(Succeed(), "failed to set graph_user password")
	Expect(dbtest.SetRolePassword(ctx, dsn, "tenant_admin", setup.TenantAdminPassword)).To(Succeed(), "failed to set tenant_admin password")

	data, err := json.Marshal(setup)
	Expect(err).NotTo(HaveOccurred(), "failed to encode suite setup")
	return data
}, func(data []byte) {
	// Runs on all nodes: store the DSN and passwords, create superuser pool.
	var setup suiteSetup
	Expect(json.Unmarshal(data, &setup)).To(Succeed(), "failed to decode suite setup")
	suDSN, appUserPassword, graphUserPassword, tenantAdminPassword = setup.DSN, setup.AppUserPassword, setup.GraphUserPassword, setup.TenantAdminPassword

	var err error
	suPool, err = newSuperuserPool()
	Expect(err).NotTo(HaveOccurred(), "failed to create superuser pool")
})

// newSuperuserPool opens suPool; the Down/Up spec replaces it mid-suite.
func newSuperuserPool() (db.Pool, error) {
	return db.NewPool(db.PoolConfig{
		DSN:          suDSN,
		MaxOpenConns: suPoolMaxConns,
		Extensions:   []string{"age", "vector"},
	})
}

var _ = AfterSuite(func() {
	if suPool != nil {
		suPool.Close()
	}
})

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func appUserDSN() string {
	dsn, err := dbtest.RoleDSN(suDSN, "app_user", appUserPassword)
	Expect(err).NotTo(HaveOccurred(), "app_user DSN")
	return dsn
}

func appUserConn() *sql.DB {
	conn, err := sql.Open("pgx", appUserDSN())
	Expect(err).NotTo(HaveOccurred(), "failed to open app_user connection")
	DeferCleanup(func() { conn.Close() })
	return conn
}

func graphUserDSN() string {
	dsn, err := dbtest.RoleDSN(suDSN, "graph_user", graphUserPassword)
	Expect(err).NotTo(HaveOccurred(), "graph_user DSN")
	return dsn
}

func graphUserConn() *sql.DB {
	conn, err := sql.Open("pgx", graphUserDSN())
	Expect(err).NotTo(HaveOccurred(), "failed to open graph_user connection")
	DeferCleanup(func() { conn.Close() })
	return conn
}

func tenantAdminDSN() string {
	dsn, err := dbtest.RoleDSN(suDSN, "tenant_admin", tenantAdminPassword)
	Expect(err).NotTo(HaveOccurred(), "tenant_admin DSN")
	return dsn
}

func tenantAdminConn() *sql.DB {
	conn, err := sql.Open("pgx", tenantAdminDSN())
	Expect(err).NotTo(HaveOccurred(), "failed to open tenant_admin connection")
	DeferCleanup(func() { conn.Close() })
	return conn
}

func setupTenant(tenantID, displayName string) {
	err := db.EnsureTenant(context.Background(), suPool, tenantID, displayName)
	Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("setupTenant(%q)", tenantID))
}

func execAsTenant(conn *sql.DB, tenantID string, fn func(tx *sql.Tx)) {
	ctx := context.Background()
	tx, err := conn.BeginTx(ctx, nil)
	Expect(err).NotTo(HaveOccurred(), "BeginTx")
	defer tx.Rollback() //nolint:errcheck

	_, err = tx.ExecContext(ctx, "SELECT set_config('app.current_tenant', $1, true)", tenantID)
	Expect(err).NotTo(HaveOccurred(), "set_config tenant")
	fn(tx)
	Expect(tx.Commit()).To(Succeed(), "Commit")
}

func execAsTenantUser(conn *sql.DB, tenantID, userID string, fn func(tx *sql.Tx)) {
	execAsTenant(conn, tenantID, func(tx *sql.Tx) {
		_, err := tx.ExecContext(context.Background(), "SELECT set_config('app.current_user', $1, true)", userID)
		Expect(err).NotTo(HaveOccurred(), "set_config user")
		fn(tx)
	})
}

func cleanupJobs(jobIDs ...string) {
	if len(jobIDs) == 0 {
		return
	}
	ctx := context.Background()
	tx, err := suPool.Begin(ctx)
	if err != nil {
		GinkgoWriter.Printf("cleanupJobs begin: %v\n", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck

	if err := tx.Exec(ctx, "ALTER TABLE jobs DISABLE TRIGGER jobs_immutable_update"); err != nil {
		GinkgoWriter.Printf("cleanupJobs disable update trigger: %v\n", err)
		return
	}
	if err := tx.Exec(ctx, "ALTER TABLE jobs DISABLE TRIGGER jobs_immutable_delete"); err != nil {
		GinkgoWriter.Printf("cleanupJobs disable delete trigger: %v\n", err)
		return
	}
	for _, id := range jobIDs {
		if err := tx.Exec(ctx, "DELETE FROM jobs WHERE job_id = $1", id); err != nil {
			GinkgoWriter.Printf("cleanupJobs delete %q: %v\n", id, err)
			return
		}
	}
	if err := tx.Exec(ctx, "ALTER TABLE jobs ENABLE TRIGGER jobs_immutable_update"); err != nil {
		GinkgoWriter.Printf("cleanupJobs enable update trigger: %v\n", err)
		return
	}
	if err := tx.Exec(ctx, "ALTER TABLE jobs ENABLE TRIGGER jobs_immutable_delete"); err != nil {
		GinkgoWriter.Printf("cleanupJobs enable delete trigger: %v\n", err)
		return
	}
	if err := tx.Commit(); err != nil {
		GinkgoWriter.Printf("cleanupJobs commit: %v\n", err)
	}
}

// expectErrorAsTenant runs fn inside a transaction with app.current_tenant
// set, then rolls back. Use this instead of execAsTenant when the operation
// inside fn is expected to fail.
func expectErrorAsTenant(conn *sql.DB, tenantID string, fn func(tx *sql.Tx)) {
	ctx := context.Background()
	tx, err := conn.BeginTx(ctx, nil)
	Expect(err).NotTo(HaveOccurred(), "BeginTx")
	defer tx.Rollback() //nolint:errcheck

	_, err = tx.ExecContext(ctx, "SELECT set_config('app.current_tenant', $1, true)", tenantID)
	Expect(err).NotTo(HaveOccurred(), "set_config tenant")
	fn(tx)
}

// expectCompletedJobWriteBlocked seeds a completed job as app_user, then
// asserts the immutability trigger refuses stmt ($1 is the job ID) with an
// error naming the completed status and that the job is still there,
// still completed.
func expectCompletedJobWriteBlocked(tenantID, displayName, jobID, stmt string) {
	setupTenant(tenantID, displayName)
	conn := appUserConn()

	execAsTenant(conn, tenantID, func(tx *sql.Tx) {
		_, err := tx.ExecContext(context.Background(),
			"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'completed', 'setup') ON CONFLICT DO NOTHING",
			jobID, tenantID)
		Expect(err).NotTo(HaveOccurred())
	})

	expectErrorAsTenant(conn, tenantID, func(tx *sql.Tx) {
		_, err := tx.ExecContext(context.Background(), stmt, jobID)
		Expect(err).To(HaveOccurred(), "%q on a completed job should be blocked", stmt)
		Expect(err.Error()).To(ContainSubstring("completed"))
	})

	execAsTenant(conn, tenantID, func(tx *sql.Tx) {
		var status string
		Expect(tx.QueryRowContext(context.Background(),
			"SELECT status FROM jobs WHERE job_id = $1", jobID).Scan(&status)).To(Succeed())
		Expect(status).To(Equal("completed"), "the refused write must leave the job unchanged")
	})
}

// ---------------------------------------------------------------------------
// Integration Tests
// ---------------------------------------------------------------------------

// Serial: the migration round trip below drops and recreates every role and
// table, so no other spec may run alongside it on a parallel node. Ginkgo
// allows Serial on a spec in an Ordered container only when the container
// itself is Serial.
var _ = Describe("Database Integration", Ordered, Serial, func() {

	// ===================================================================
	// Connection Pool
	// ===================================================================

	Describe("Connection Pool", func() {
		It("connects and executes a simple query", func() {
			pool, err := db.NewPool(db.PoolConfig{
				DSN:          suDSN,
				MaxOpenConns: 2,
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.Close)

			ctx := context.Background()
			row := pool.QueryRow(ctx, "SELECT 1")
			var got int
			Expect(row.Scan(&got)).To(Succeed())
			Expect(got).To(Equal(1))
		})

		It("reports healthy status", func() {
			pool, err := db.NewPool(db.PoolConfig{
				DSN:          suDSN,
				MaxOpenConns: 5,
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.Close)

			ctx := context.Background()
			hs, err := pool.Health(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(hs.Connected).To(BeTrue())
			Expect(hs.MaxOpen).To(BeNumerically(">", 0))
		})

		It("verifies required extensions are present", func() {
			pool, err := db.NewPool(db.PoolConfig{
				DSN:          suDSN,
				MaxOpenConns: 2,
				Extensions:   []string{"age", "vector"},
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.Close)

			Expect(pool.VerifyExtensions(context.Background())).To(Succeed())
		})

		It("reports missing extensions via ExtensionError", func() {
			pool, err := db.NewPool(db.PoolConfig{
				DSN:          suDSN,
				MaxOpenConns: 2,
				Extensions:   []string{"age", "nonexistent_ext_xyz"},
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.Close)

			err = pool.VerifyExtensions(context.Background())
			Expect(err).To(HaveOccurred())

			var extErr *db.ExtensionError
			Expect(errors.As(err, &extErr)).To(BeTrue())
			Expect(extErr.Missing).To(ContainElement("nonexistent_ext_xyz"))
		})

		It("supports idempotent close", func() {
			pool, err := db.NewPool(db.PoolConfig{
				DSN:          suDSN,
				MaxOpenConns: 2,
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(pool.Close()).To(Succeed())
			// Second close must not panic.
			Expect(pool.Close()).To(Succeed())
		})
	})

	// ===================================================================
	// Migrations
	// ===================================================================

	Describe("Migrations", func() {
		It("reports the current migration version", func() {
			migrator, err := db.NewMigrator(suDSN)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(migrator.Close)

			version, dirty, err := migrator.Version(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(db.LatestMigrationVersion()).To(Equal(version), "the schema is at the latest embedded migration")
			Expect(dirty).To(BeFalse())
		})

		It("runs Up idempotently", func() {
			migrator, err := db.NewMigrator(suDSN)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(migrator.Close)

			Expect(migrator.Up(context.Background())).To(Succeed())
		})

		// This spec must run before any tenant is provisioned (i.e. before
		// the "Tenant Isolation (RLS)" describe below, and nowhere else in
		// this file). 001_initial_schema.down.sql drops the app_user and
		// graph_user roles outright; if any tenant has been created by
		// then, its per-tenant graph schema (owned by graph_user via the
		// tenant_graph_create trigger) still exists and Postgres refuses
		// to drop a role that owns objects — DROP ROLE graph_user fails
		// with "cannot be dropped because some objects depend on it".
		// Placing this spec first, right after "runs Up idempotently" and
		// before any setupTenant() call in the file, keeps Down() clean.
		//
		// Down()+Up() also recreates app_user/graph_user/tenant_admin via
		// `CREATE ROLE ... LOGIN` with no password, wiping the passwords
		// SynchronizedBeforeSuite set once at suite start. Other specs
		// authenticate as those roles via appUserConn()/graphUserConn()/
		// tenantAdminConn(), so this spec re-applies the same
		// ALTER ROLE statements before returning to leave the suite in the
		// state downstream specs expect.
		It("runs Up, Down, and Up again without error, ending at the latest version", func() {
			migrator, err := db.NewMigrator(suDSN)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(migrator.Close)

			// The teardown refuses while the audit log holds records (see the
			// next spec); an operator exports them and drops the database
			// instead. This disposable test database clears them as the
			// owner, past the append-only triggers, so the round trip can run.
			Expect(suPool.Exec(context.Background(), `
				BEGIN;
				SET LOCAL session_replication_role = replica;
				DELETE FROM identity_events;
				COMMIT;`)).To(Succeed())

			ctx := context.Background()
			before := suPoolBackendPIDs(ctx)

			Expect(migrator.Down(context.Background())).To(Succeed())

			version, dirty, err := migrator.Version(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(dirty).To(BeFalse())
			Expect(version).To(Equal(uint(0)), "expected no migrations applied after Down")

			// The result-cache trigger functions are CREATE OR REPLACE, so Up
			// would not notice ones Down left behind; check they are gone.
			var leftover int
			Expect(suPool.QueryRow(ctx, `SELECT
				  (SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
				   WHERE n.nspname = 'public' AND p.proname IN ('prevent_cache_audit_mutation', 'require_running_job_for_cache_record'))
				+ (SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'job_cache_%')`).Scan(&leftover)).To(Succeed())
			Expect(leftover).To(BeZero(), "Down left result-cache trigger functions or triggers behind")

			Expect(migrator.Up(context.Background())).To(Succeed())

			version, dirty, err = migrator.Version(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(db.LatestMigrationVersion()).To(Equal(version), "the schema is at the latest embedded migration")
			Expect(dirty).To(BeFalse())

			// Replace suPool so no later spec reuses a backend from before
			// the round trip. Its DDL can overflow PostgreSQL's shared
			// invalidation queue for backends already lagging behind it,
			// which resets their caches. Apache AGE 1.5.0 then fails that
			// backend's next statement with "label (relation) cache
			// corrupted" if it ever ran drop_graph, as
			// dbtest.HardDeleteTenantSQL does in other files' cleanup
			// (apache/age#2245; no PG16 release has the fix yet).
			Expect(suPool.Close()).To(Succeed(), "failed to close superuser pool")
			suPool, err = newSuperuserPool()
			Expect(err).NotTo(HaveOccurred(), "failed to recreate superuser pool")

			// Restore role passwords wiped by the Down/Up round trip so
			// later specs' appUserConn()/graphUserConn() can still
			// authenticate (mirrors SynchronizedBeforeSuite).
			Expect(dbtest.SetRolePassword(ctx, suDSN, "app_user", appUserPassword)).To(Succeed(), "failed to restore app_user password")
			Expect(dbtest.SetRolePassword(ctx, suDSN, "graph_user", graphUserPassword)).To(Succeed(), "failed to restore graph_user password")
			Expect(dbtest.SetRolePassword(ctx, suDSN, "tenant_admin", tenantAdminPassword)).To(Succeed(), "failed to restore tenant_admin password")

			for pid := range suPoolBackendPIDs(ctx) {
				Expect(before).NotTo(HaveKey(pid), "suPool still uses backend %d from before the Down/Up round trip", pid)
			}
		})

		It("refuses the teardown while identity_events holds audit records, leaving them in place", func() {
			// Run the down file in a transaction that is rolled back, as
			// golang-migrate would mark the version dirty on a refused Down.
			ctx := context.Background()
			down, err := migrations.FS.ReadFile("001_initial_schema.down.sql")
			Expect(err).NotTo(HaveOccurred())
			suDB, err := sql.Open("pgx", suDSN)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(suDB.Close)

			const id = "teardown-guard"
			Expect(db.EnsureTenant(ctx, suPool, id, id)).To(Succeed())
			countEvents := func() int {
				var n int
				Expect(suDB.QueryRowContext(ctx, "SELECT count(*) FROM identity_events WHERE tenant_id = $1", id).Scan(&n)).To(Succeed())
				return n
			}
			before := countEvents()

			tx, err := suDB.BeginTx(ctx, nil)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = tx.Rollback() }()
			_, err = tx.ExecContext(ctx, `INSERT INTO identity_events (action, kind, tenant_id, identity_id, actor, reason, request, attestation)
				VALUES ('delete', 'tenant', $1, $1, 'operator', 'teardown guard spec', '\x7b7d', '\x00')`, id)
			Expect(err).NotTo(HaveOccurred())

			_, err = tx.ExecContext(ctx, string(down))
			Expect(err).To(MatchError(ContainSubstring("cannot tear down the schema: identity_events holds")))
			Expect(err).To(MatchError(ContainSubstring("which are permanent. To decommission this database, " +
				"export them with crosscodexd admin identity export --out <file>, then drop the database instead of running this teardown")))
			Expect(tx.Rollback()).To(Succeed())

			Expect(countEvents()).To(Equal(before), "a refused teardown leaves the audit log unchanged")
			var tables int
			Expect(suDB.QueryRowContext(ctx, "SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename IN ('identity_events', 'tenants')").Scan(&tables)).To(Succeed())
			Expect(tables).To(Equal(2), "a refused teardown drops nothing")
		})

		It("returns a wrapped ErrMigrationDirty from Down() when the version is marked dirty", func() {
			migrator, err := db.NewMigrator(suDSN)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(migrator.Close)

			Expect(migrator.Up(context.Background())).To(Succeed())

			// Force a dirty version row directly -- golang-migrate's own
			// Down()/Up() check this flag before doing anything and abort
			// immediately if set, so this is the only way to reach the
			// dirty-migration branch without a real mid-migration crash.
			suDB, err := sql.Open("pgx", suDSN)
			Expect(err).NotTo(HaveOccurred())
			// Registered via DeferCleanup (not a plain `defer`) so it runs as
			// part of Ginkgo's cleanup phase, after -- not before -- the
			// dirty-flag reset registered below. A plain `defer` would close
			// suDB the instant this closure unwinds (including on a failed
			// Expect, since Fail() panics), which happens before Ginkgo's
			// DeferCleanup queue runs; the reset would then fail against an
			// already-closed connection.
			DeferCleanup(func() { suDB.Close() })
			_, err = suDB.ExecContext(context.Background(), "UPDATE schema_migrations SET dirty = true")
			Expect(err).NotTo(HaveOccurred())

			// Registered before the assertions below so the dirty flag is
			// always cleared -- even if Down() unexpectedly succeeds or the
			// error doesn't wrap ErrMigrationDirty as expected. Ginkgo's fail
			// handler unwinds this goroutine on a failed Expect, so a plain
			// sequential reset after the assertions would never run in that
			// case, leaving dirty = true in the shared database. DeferCleanup
			// callbacks run LIFO, so this reset (registered after the suDB.Close
			// cleanup above) executes first, while suDB is still open.
			DeferCleanup(func() {
				_, err := suDB.ExecContext(context.Background(), "UPDATE schema_migrations SET dirty = false")
				Expect(err).NotTo(HaveOccurred())
			})

			err = migrator.Down(context.Background())
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, db.ErrMigrationDirty)).To(BeTrue(), "expected error to wrap db.ErrMigrationDirty, got: %v", err)
		})

		// golang-migrate alone fails on a version it has no file for with a
		// bare "no migration found for version N".
		DescribeTable("refuses Up on a database ahead of the embedded migrations, leaving it unchanged",
			func(version int64, dirty bool, want types.GomegaMatcher) {
				ctx := context.Background()
				suDB, err := sql.Open("pgx", suDSN)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { suDB.Close() })
				latest, err := db.LatestMigrationVersion()
				Expect(err).NotTo(HaveOccurred())
				// Registered first so the shared database is restored even
				// when an assertion fails; cleanups run LIFO, before suDB.Close.
				DeferCleanup(func() {
					_, err := suDB.ExecContext(ctx, "UPDATE schema_migrations SET version = $1, dirty = false", latest)
					Expect(err).NotTo(HaveOccurred())
				})
				_, err = suDB.ExecContext(ctx, "UPDATE schema_migrations SET version = $1, dirty = $2", version, dirty)
				Expect(err).NotTo(HaveOccurred())
				state := func() string {
					var v int64
					var d bool
					var tables int
					Expect(suDB.QueryRowContext(ctx, `SELECT version, dirty,
						(SELECT count(*) FROM pg_tables WHERE schemaname = 'public') FROM schema_migrations`).Scan(&v, &d, &tables)).To(Succeed())
					return fmt.Sprintf("version %d dirty %t tables %d", v, d, tables)
				}
				before := state()

				migrator, err := db.NewMigrator(suDSN)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(migrator.Close)
				err = migrator.Up(ctx)
				Expect(err).To(want)
				Expect(err).NotTo(MatchError(ContainSubstring("no migration found")))
				Expect(state()).To(Equal(before), "a refused Up changes nothing")
			},
			Entry("version 4, from an earlier pre-release build", int64(4), false, And(
				MatchError(db.ErrPreReleaseSchema),
				MatchError(ContainSubstring("its schema is at version 4")),
				MatchError(ContainSubstring("task deploy:down VOLUMES=1")))),
			Entry("version 2, dirty, from an earlier pre-release build", int64(2), true, And(
				MatchError(db.ErrPreReleaseSchema),
				MatchError(ContainSubstring("its schema is at version 2")))),
			Entry("a version newer than any pre-release build", db.ExportLastPreReleaseVersion+1, false, And(
				MatchError(ContainSubstring("newer than this crosscodexd")),
				MatchError(ContainSubstring("Upgrade crosscodexd")))),
		)
	})

	// ===================================================================
	// Tenant Isolation (RLS)
	// ===================================================================

	Describe("Tenant Isolation (RLS)", func() {
		Context("when two tenants exist", func() {
			BeforeEach(func() {
				setupTenant("iso-alpha", "Alpha Corp")
				setupTenant("iso-beta", "Beta Inc")
			})

			It("isolates jobs between tenants", func() {
				conn := appUserConn()

				// Insert a job for alpha.
				execAsTenant(conn, "iso-alpha", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						"job-iso-a1", "iso-alpha")
					Expect(err).NotTo(HaveOccurred())
				})

				// Insert a job for beta.
				execAsTenant(conn, "iso-beta", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						"job-iso-b1", "iso-beta")
					Expect(err).NotTo(HaveOccurred())
				})

				// Query as alpha: should see only alpha's job.
				execAsTenant(conn, "iso-alpha", func(tx *sql.Tx) {
					rows, err := tx.QueryContext(context.Background(), "SELECT job_id FROM jobs")
					Expect(err).NotTo(HaveOccurred())
					defer rows.Close()

					var ids []string
					for rows.Next() {
						var id string
						Expect(rows.Scan(&id)).To(Succeed())
						ids = append(ids, id)
					}
					Expect(rows.Err()).NotTo(HaveOccurred())
					for _, id := range ids {
						Expect(id).To(HavePrefix("job-iso-a"))
					}
					Expect(ids).NotTo(BeEmpty(), "alpha tenant sees zero jobs")
				})
			})
		})

		Context("when no tenant context is set", func() {
			It("returns zero rows (fail closed)", func() {
				setupTenant("iso-nocontext", "NoCtx Corp")
				conn := appUserConn()

				// Insert a job as the tenant.
				execAsTenant(conn, "iso-nocontext", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						"job-nocontext-1", "iso-nocontext")
					Expect(err).NotTo(HaveOccurred())
				})

				// Query without setting tenant.
				ctx := context.Background()
				tx, err := conn.BeginTx(ctx, nil)
				Expect(err).NotTo(HaveOccurred())
				defer tx.Rollback() //nolint:errcheck

				var count int
				Expect(tx.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&count)).To(Succeed())
				Expect(count).To(Equal(0))
			})
		})

		Context("when attempting cross-tenant writes", func() {
			It("blocks cross-tenant INSERT via RLS WITH CHECK", func() {
				setupTenant("iso-cross-src", "Source Corp")
				setupTenant("iso-cross-dst", "Dest Corp")
				conn := appUserConn()

				expectErrorAsTenant(conn, "iso-cross-src", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'attacker')",
						"job-cross-write-1", "iso-cross-dst")
					Expect(err).To(HaveOccurred(), "cross-tenant write should be blocked by RLS WITH CHECK")
				})

				// Verify no data was written for the destination tenant.
				execAsTenant(conn, "iso-cross-dst", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT count(*) FROM jobs WHERE job_id = $1", "job-cross-write-1").Scan(&count)).To(Succeed())
					Expect(count).To(Equal(0), "cross-tenant write leaked data")
				})
			})
		})

		Context("when tenant ID is empty string", func() {
			It("matches zero rows", func() {
				setupTenant("iso-empty", "Empty Corp")
				conn := appUserConn()

				execAsTenant(conn, "iso-empty", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						"job-empty-1", "iso-empty")
					Expect(err).NotTo(HaveOccurred())
				})

				execAsTenant(conn, "", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(), "SELECT count(*) FROM jobs").Scan(&count)).To(Succeed())
					Expect(count).To(Equal(0))
				})
			})
		})

		Context("when SQL injection is attempted via set_config", func() {
			It("treats malicious input as a literal string", func() {
				setupTenant("iso-sqli", "SQLI Corp")
				conn := appUserConn()

				execAsTenant(conn, "iso-sqli", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						"job-sqli-1", "iso-sqli")
					Expect(err).NotTo(HaveOccurred())
				})

				malicious := "' OR '1'='1"
				execAsTenant(conn, malicious, func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(), "SELECT count(*) FROM jobs").Scan(&count)).To(Succeed())
					Expect(count).To(Equal(0))
				})

				// Verify the jobs table is still intact.
				execAsTenant(conn, "iso-sqli", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(), "SELECT count(*) FROM jobs").Scan(&count)).To(Succeed())
					Expect(count).To(BeNumerically(">=", 1))
				})
			})
		})

		Context("when attempting tenant reassignment via UPDATE", func() {
			It("blocks UPDATE of tenant_id via RLS WITH CHECK", func() {
				setupTenant("iso-reassign-src", "Reassign Src")
				setupTenant("iso-reassign-dst", "Reassign Dst")
				conn := appUserConn()

				execAsTenant(conn, "iso-reassign-src", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						"job-reassign-1", "iso-reassign-src")
					Expect(err).NotTo(HaveOccurred())
				})

				ctx := context.Background()
				tx, err := conn.BeginTx(ctx, nil)
				Expect(err).NotTo(HaveOccurred())
				defer tx.Rollback() //nolint:errcheck

				_, err = tx.ExecContext(ctx, "SELECT set_config('app.current_tenant', $1, true)", "iso-reassign-src")
				Expect(err).NotTo(HaveOccurred())
				_, err = tx.ExecContext(ctx,
					"UPDATE jobs SET tenant_id = $1 WHERE job_id = $2",
					"iso-reassign-dst", "job-reassign-1")
				Expect(err).To(HaveOccurred(), "UPDATE tenant_id should be blocked by RLS WITH CHECK")

				// Verify the job is still owned by the source tenant.
				execAsTenant(conn, "iso-reassign-src", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT count(*) FROM jobs WHERE job_id = $1", "job-reassign-1").Scan(&count)).To(Succeed())
					Expect(count).To(Equal(1))
				})
			})
		})

		Context("when a transaction is rolled back", func() {
			It("clears SET LOCAL tenant context", func() {
				setupTenant("iso-rollback", "Rollback Corp")
				conn := appUserConn()
				ctx := context.Background()

				tx, err := conn.BeginTx(ctx, nil)
				Expect(err).NotTo(HaveOccurred())

				_, err = tx.ExecContext(ctx, "SELECT set_config('app.current_tenant', $1, true)", "iso-rollback")
				Expect(err).NotTo(HaveOccurred())

				var tenantInTx string
				Expect(tx.QueryRowContext(ctx, "SELECT current_setting('app.current_tenant', true)").Scan(&tenantInTx)).To(Succeed())
				Expect(tenantInTx).To(Equal("iso-rollback"))

				Expect(tx.Rollback()).To(Succeed())

				// After rollback, SET LOCAL should have been reverted.
				tx2, err := conn.BeginTx(ctx, nil)
				Expect(err).NotTo(HaveOccurred())
				defer tx2.Rollback() //nolint:errcheck

				var tenantAfter string
				Expect(tx2.QueryRowContext(ctx, "SELECT current_setting('app.current_tenant', true)").Scan(&tenantAfter)).To(Succeed())
				Expect(tenantAfter).NotTo(Equal("iso-rollback"), "SET LOCAL tenant persisted after rollback")
			})
		})

		Context("analysis_results and relationship_candidates tables", func() {
			seedJob := func(conn *sql.DB, tenantID, jobID string) {
				execAsTenant(conn, tenantID, func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						jobID, tenantID)
					Expect(err).NotTo(HaveOccurred())
				})
			}

			It("blocks cross-tenant INSERT into analysis_results via RLS WITH CHECK", func() {
				setupTenant("iso-ar-src", "AR Source Corp")
				setupTenant("iso-ar-dst", "AR Dest Corp")
				conn := appUserConn()
				seedJob(conn, "iso-ar-dst", "job-ar-1")

				expectErrorAsTenant(conn, "iso-ar-src", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO analysis_results (tenant_id, job_id, analyzer_name, result_data) VALUES ($1, $2, 'classify', '[]')",
						"iso-ar-dst", "job-ar-1")
					Expect(err).To(HaveOccurred(), "cross-tenant write should be blocked by RLS WITH CHECK")
				})

				execAsTenant(conn, "iso-ar-dst", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT count(*) FROM analysis_results WHERE job_id = $1", "job-ar-1").Scan(&count)).To(Succeed())
					Expect(count).To(Equal(0), "cross-tenant write leaked data")
				})
			})

			It("fails closed on analysis_results when no tenant context is set", func() {
				setupTenant("iso-ar-nocontext", "AR NoCtx Corp")
				conn := appUserConn()
				seedJob(conn, "iso-ar-nocontext", "job-ar-2")
				execAsTenant(conn, "iso-ar-nocontext", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO analysis_results (tenant_id, job_id, analyzer_name, result_data) VALUES ($1, $2, 'classify', '[]')",
						"iso-ar-nocontext", "job-ar-2")
					Expect(err).NotTo(HaveOccurred())
				})

				ctx := context.Background()
				tx, err := conn.BeginTx(ctx, nil)
				Expect(err).NotTo(HaveOccurred())
				defer tx.Rollback() //nolint:errcheck

				var count int
				Expect(tx.QueryRowContext(ctx, "SELECT count(*) FROM analysis_results").Scan(&count)).To(Succeed())
				Expect(count).To(Equal(0))
			})

			It("treats SQL injection via set_config as a literal tenant string for relationship_candidates", func() {
				setupTenant("iso-rc-sqli", "RC SQLI Corp")
				conn := appUserConn()
				seedJob(conn, "iso-rc-sqli", "job-rc-1")
				execAsTenant(conn, "iso-rc-sqli", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO relationship_candidates (tenant_id, job_id, source_id, target_id, similarity_score) VALUES ($1, $2, 'AC-1', 'AC-2', 80.0)",
						"iso-rc-sqli", "job-rc-1")
					Expect(err).NotTo(HaveOccurred())
				})

				malicious := "' OR '1'='1"
				execAsTenant(conn, malicious, func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(), "SELECT count(*) FROM relationship_candidates").Scan(&count)).To(Succeed())
					Expect(count).To(Equal(0))
				})

				execAsTenant(conn, "iso-rc-sqli", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(), "SELECT count(*) FROM relationship_candidates").Scan(&count)).To(Succeed())
					Expect(count).To(BeNumerically(">=", 1))
				})
			})

			It("blocks cross-tenant UPDATE of relationship_candidates tenant_id via RLS WITH CHECK", func() {
				setupTenant("iso-rc-reassign-src", "RC Reassign Src")
				setupTenant("iso-rc-reassign-dst", "RC Reassign Dst")
				conn := appUserConn()
				seedJob(conn, "iso-rc-reassign-src", "job-rc-2")
				execAsTenant(conn, "iso-rc-reassign-src", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO relationship_candidates (tenant_id, job_id, source_id, target_id, similarity_score) VALUES ($1, $2, 'AC-1', 'AC-2', 80.0)",
						"iso-rc-reassign-src", "job-rc-2")
					Expect(err).NotTo(HaveOccurred())
				})

				ctx := context.Background()
				tx, err := conn.BeginTx(ctx, nil)
				Expect(err).NotTo(HaveOccurred())
				defer tx.Rollback() //nolint:errcheck

				_, err = tx.ExecContext(ctx, "SELECT set_config('app.current_tenant', $1, true)", "iso-rc-reassign-src")
				Expect(err).NotTo(HaveOccurred())
				_, err = tx.ExecContext(ctx,
					"UPDATE relationship_candidates SET tenant_id = $1 WHERE job_id = $2 AND source_id = 'AC-1' AND target_id = 'AC-2'",
					"iso-rc-reassign-dst", "job-rc-2")
				Expect(err).To(HaveOccurred(), "UPDATE tenant_id should be blocked by RLS WITH CHECK")

				// Verify the row still belongs to the source tenant, unaltered.
				execAsTenant(conn, "iso-rc-reassign-src", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT count(*) FROM relationship_candidates WHERE job_id = $1 AND source_id = 'AC-1' AND target_id = 'AC-2'",
						"job-rc-2").Scan(&count)).To(Succeed())
					Expect(count).To(Equal(1), "blocked UPDATE must not have altered the row's tenant_id")
				})
			})
		})
	})

	var _ = Describe("Tenant Provisioning (EnsureTenant)", func() {
		var ctx context.Context

		BeforeEach(func() {
			if suPool == nil {
				Skip("TEST_DATABASE_DSN not set — run: task test:integration:db")
			}
			ctx = context.Background()
		})

		countTenant := func(id string) int {
			var n int
			Expect(suPool.QueryRow(ctx,
				"SELECT count(*) FROM tenants WHERE tenant_id = $1", id).Scan(&n)).To(Succeed())
			return n
		}

		AfterEach(func() {
			// Best-effort cleanup of tenants this suite may have created.
			for _, id := range []string{"provision-test", "provision-a", "provision-b", "rogue"} {
				stmt, err := dbtest.HardDeleteTenantSQL(id)
				Expect(err).NotTo(HaveOccurred())
				_ = suPool.Exec(ctx, stmt)
			}
		})

		It("creates exactly one tenant row (positive)", func() {
			Expect(db.EnsureTenant(ctx, suPool, "provision-test", "Provision Test")).To(Succeed())
			Expect(countTenant("provision-test")).To(Equal(1))
		})

		It("is idempotent and does not overwrite display_name", func() {
			Expect(db.EnsureTenant(ctx, suPool, "provision-test", "First Name")).To(Succeed())
			Expect(db.EnsureTenant(ctx, suPool, "provision-test", "Second Name")).To(Succeed())
			Expect(countTenant("provision-test")).To(Equal(1))
			var name string
			Expect(suPool.QueryRow(ctx,
				"SELECT display_name FROM tenants WHERE tenant_id = $1", "provision-test").Scan(&name)).To(Succeed())
			Expect(name).To(Equal("First Name"))
		})

		It("fires the tenant_graph_create trigger (per-tenant graph schema exists)", func() {
			Expect(db.EnsureTenant(ctx, suPool, "provision-test", "Provision Test")).To(Succeed())
			var n int
			Expect(suPool.QueryRow(ctx,
				"SELECT count(*) FROM information_schema.schemata WHERE schema_name = $1",
				"crosscodex_provision-test").Scan(&n)).To(Succeed())
			Expect(n).To(Equal(1), "expected per-tenant graph schema created by AFTER INSERT trigger")
		})

		It("fixes #113: a tenant-scoped catalogs insert succeeds after provisioning", func() {
			Expect(db.EnsureTenant(ctx, suPool, "provision-test", "Provision Test")).To(Succeed())

			appPool, err := db.NewPool(db.PoolConfig{DSN: appUserDSN()})
			Expect(err).NotTo(HaveOccurred())
			defer appPool.Close()

			tc := db.NewTenantPool(appPool)
			tctx, err := tenant.WithTenant(ctx, "provision-test")
			Expect(err).NotTo(HaveOccurred())

			tx, err := tc.Begin(tctx)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = tx.Rollback() }()

			err = tx.Exec(tctx,
				`INSERT INTO catalogs (catalog_id, tenant_id, name, version, source_type, object_path)
				 VALUES ($1, $2, $3, $4, $5, $6)`,
				"cat-113", "provision-test", "FK Repro", "1.0", "oscal", "test-fixture")
			Expect(err).NotTo(HaveOccurred(), "catalogs FK insert should succeed once tenant is provisioned")
			Expect(tx.Commit()).To(Succeed())
		})

		It("blocks provisioning on the app_user role and creates no row (negative: privilege boundary)", func() {
			appPool, err := db.NewPool(db.PoolConfig{DSN: appUserDSN()})
			Expect(err).NotTo(HaveOccurred())
			defer appPool.Close()

			err = db.EnsureTenant(ctx, appPool, "rogue", "Rogue Corp")
			Expect(err).To(HaveOccurred(), "app_user must not be able to provision tenants")
			Expect(countTenant("rogue")).To(Equal(0), "no rogue tenant row must exist")
		})

		It("provisioning a new tenant does not expose an existing tenant's rows (negative: isolation preserved)", func() {
			Expect(db.EnsureTenant(ctx, suPool, "provision-a", "Tenant A")).To(Succeed())

			appPool, err := db.NewPool(db.PoolConfig{DSN: appUserDSN()})
			Expect(err).NotTo(HaveOccurred())
			defer appPool.Close()
			tc := db.NewTenantPool(appPool)

			// Tenant A inserts a catalog.
			actx, err := tenant.WithTenant(ctx, "provision-a")
			Expect(err).NotTo(HaveOccurred())
			txA, err := tc.Begin(actx)
			Expect(err).NotTo(HaveOccurred())
			Expect(txA.Exec(actx,
				`INSERT INTO catalogs (catalog_id, tenant_id, name, version, source_type, object_path)
				 VALUES ($1, $2, $3, $4, $5, $6)`,
				"cat-a", "provision-a", "A", "1.0", "oscal", "fixture")).To(Succeed())
			Expect(txA.Commit()).To(Succeed())

			// Now provision tenant B.
			Expect(db.EnsureTenant(ctx, suPool, "provision-b", "Tenant B")).To(Succeed())

			// Tenant B must see zero catalogs (A's row is not exposed).
			bctx, err := tenant.WithTenant(ctx, "provision-b")
			Expect(err).NotTo(HaveOccurred())
			txB, err := tc.Begin(bctx)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = txB.Rollback() }()
			row := txB.QueryRow(bctx, "SELECT count(*) FROM catalogs")
			var n int
			Expect(row.Scan(&n)).To(Succeed())
			Expect(n).To(Equal(0), "tenant B must not see tenant A's catalog after provisioning")
		})
	})

	// ===================================================================
	// Job Ownership
	// ===================================================================

	Describe("Job Ownership", func() {
		It("isolates jobs between users within the same tenant", func() {
			setupTenant("own-tenant", "Ownership Corp")
			conn := appUserConn()

			execAsTenantUser(conn, "own-tenant", "alice", func(tx *sql.Tx) {
				_, err := tx.ExecContext(context.Background(),
					"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', $3) ON CONFLICT DO NOTHING",
					"job-own-alice-1", "own-tenant", "alice")
				Expect(err).NotTo(HaveOccurred())
			})

			execAsTenantUser(conn, "own-tenant", "bob", func(tx *sql.Tx) {
				_, err := tx.ExecContext(context.Background(),
					"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', $3) ON CONFLICT DO NOTHING",
					"job-own-bob-1", "own-tenant", "bob")
				Expect(err).NotTo(HaveOccurred())
			})

			// Alice sees only her own job.
			execAsTenantUser(conn, "own-tenant", "alice", func(tx *sql.Tx) {
				rows, err := tx.QueryContext(context.Background(), "SELECT job_id, created_by FROM jobs")
				Expect(err).NotTo(HaveOccurred())
				defer rows.Close()

				var ids []string
				for rows.Next() {
					var id, creator string
					Expect(rows.Scan(&id, &creator)).To(Succeed())
					Expect(creator).To(Equal("alice"), fmt.Sprintf("alice sees job by %q (id=%s)", creator, id))
					ids = append(ids, id)
				}
				Expect(ids).NotTo(BeEmpty(), "alice sees zero jobs")
			})

			// Service-level (tenant only, no user) sees both.
			execAsTenant(conn, "own-tenant", func(tx *sql.Tx) {
				var count int
				Expect(tx.QueryRowContext(context.Background(), "SELECT count(*) FROM jobs").Scan(&count)).To(Succeed())
				Expect(count).To(BeNumerically(">=", 2))
			})
		})
	})

	// ===================================================================
	// Immutability Triggers
	// ===================================================================

	Describe("Immutability Triggers", func() {
		Context("completed jobs", func() {
			DescribeTable("blocks writes to a completed job", expectCompletedJobWriteBlocked,
				Entry("UPDATE", "imm-update", "Imm Update Corp", "job-imm-upd-1",
					`UPDATE jobs SET config = '{"retry": true}' WHERE job_id = $1`),
				Entry("DELETE", "imm-del", "Imm Delete Corp", "job-imm-del-1",
					"DELETE FROM jobs WHERE job_id = $1"),
			)
		})

		Context("pending jobs", func() {
			It("allows UPDATE of a pending job", func() {
				setupTenant("imm-pend", "Imm Pending Corp")
				conn := appUserConn()

				execAsTenant(conn, "imm-pend", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						"job-imm-pend-1", "imm-pend")
					Expect(err).NotTo(HaveOccurred())
				})

				execAsTenant(conn, "imm-pend", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"UPDATE jobs SET config = '{\"updated\": true}' WHERE job_id = $1", "job-imm-pend-1")
					Expect(err).NotTo(HaveOccurred())
				})
			})

			It("allows transition from pending to completed", func() {
				setupTenant("imm-trans", "Imm Transition Corp")
				jobID := dbtest.TestID("job-imm-trans")
				DeferCleanup(func() { cleanupJobs(jobID) })
				conn := appUserConn()

				execAsTenant(conn, "imm-trans", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup')",
						jobID, "imm-trans")
					Expect(err).NotTo(HaveOccurred())
				})

				execAsTenant(conn, "imm-trans", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"UPDATE jobs SET status = 'completed' WHERE job_id = $1", jobID)
					Expect(err).NotTo(HaveOccurred())
				})
			})
		})

		Context("classification write-once", func() {
			It("blocks UPDATE and DELETE on classifications", func() {
				setupTenant("imm-class", "Imm Class Corp")
				conn := appUserConn()

				// Insert a catalog first (classifications have an FK to catalogs).
				execAsTenant(conn, "imm-class", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO catalogs (catalog_id, tenant_id, name, version, source_type, object_path) VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING",
						"cat-imm-class-1", "imm-class", "test-catalog", "1.0", "oscal", "/path/to/catalog")
					Expect(err).NotTo(HaveOccurred())
				})

				execAsTenant(conn, "imm-class", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO classifications (catalog_id, control_id, type, level, tenant_id) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING",
						"cat-imm-class-1", "AC-1", "nist", "moderate", "imm-class")
					Expect(err).NotTo(HaveOccurred())
				})

				// Update classification is blocked.
				expectErrorAsTenant(conn, "imm-class", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"UPDATE classifications SET level = 'high' WHERE catalog_id = $1 AND control_id = $2 AND type = $3",
						"cat-imm-class-1", "AC-1", "nist")
					Expect(err).To(HaveOccurred(), "update classification should be blocked (write-once)")
					Expect(err.Error()).To(ContainSubstring("classification"))
				})

				// Delete classification is blocked.
				expectErrorAsTenant(conn, "imm-class", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"DELETE FROM classifications WHERE catalog_id = $1 AND control_id = $2 AND type = $3",
						"cat-imm-class-1", "AC-1", "nist")
					Expect(err).To(HaveOccurred(), "delete classification should be blocked (write-once)")
					Expect(err.Error()).To(ContainSubstring("classification"))
				})
			})
		})

		Context("vote summaries for completed jobs", func() {
			It("blocks UPDATE and DELETE when parent job is completed", func() {
				setupTenant("imm-vote-c", "Imm VoteC Corp")
				conn := appUserConn()

				execAsTenant(conn, "imm-vote-c", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'completed', 'setup') ON CONFLICT DO NOTHING",
						"job-imm-vote-c-1", "imm-vote-c")
					Expect(err).NotTo(HaveOccurred())
					_, err = tx.ExecContext(context.Background(),
						"INSERT INTO vote_summaries (job_id, source_id, target_id, analyzer_name, consensus, confidence, viability, tenant_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT DO NOTHING",
						"job-imm-vote-c-1", "src-1", "tgt-1", "relationship", "agree", 0.95, 0.90, "imm-vote-c")
					Expect(err).NotTo(HaveOccurred())
				})

				expectErrorAsTenant(conn, "imm-vote-c", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"UPDATE vote_summaries SET confidence = 0.5 WHERE job_id = $1 AND source_id = $2 AND target_id = $3",
						"job-imm-vote-c-1", "src-1", "tgt-1")
					Expect(err).To(HaveOccurred(), "update vote_summary of completed job should be blocked")
					Expect(err.Error()).To(ContainSubstring("completed"))
				})

				expectErrorAsTenant(conn, "imm-vote-c", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"DELETE FROM vote_summaries WHERE job_id = $1 AND source_id = $2 AND target_id = $3",
						"job-imm-vote-c-1", "src-1", "tgt-1")
					Expect(err).To(HaveOccurred(), "delete vote_summary of completed job should be blocked")
					Expect(err.Error()).To(ContainSubstring("completed"))
				})
			})
		})

		Context("vote summaries for pending jobs", func() {
			It("allows UPDATE when parent job is pending", func() {
				setupTenant("imm-vote-p", "Imm VoteP Corp")
				conn := appUserConn()

				execAsTenant(conn, "imm-vote-p", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						"job-imm-vote-p-1", "imm-vote-p")
					Expect(err).NotTo(HaveOccurred())
					_, err = tx.ExecContext(context.Background(),
						"INSERT INTO vote_summaries (job_id, source_id, target_id, analyzer_name, consensus, confidence, viability, tenant_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT DO NOTHING",
						"job-imm-vote-p-1", "src-1", "tgt-1", "relationship", "agree", 0.9, 0.8, "imm-vote-p")
					Expect(err).NotTo(HaveOccurred())
				})

				execAsTenant(conn, "imm-vote-p", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"UPDATE vote_summaries SET confidence = 0.75 WHERE job_id = $1 AND source_id = $2 AND target_id = $3",
						"job-imm-vote-p-1", "src-1", "tgt-1")
					Expect(err).NotTo(HaveOccurred())
				})
			})

			It("keys rows by contribution and refuses a row without one or with an empty one", func() {
				setupTenant("imm-vote-k", "Imm VoteK Corp")
				conn := appUserConn()
				insert := "INSERT INTO vote_summaries (job_id, source_id, target_id, analyzer_name, consensus, confidence, viability, tenant_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)"

				execAsTenant(conn, "imm-vote-k", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						"job-imm-vote-k-1", "imm-vote-k")
					Expect(err).NotTo(HaveOccurred())
					_, err = tx.ExecContext(context.Background(), insert,
						"job-imm-vote-k-1", "src-1", "tgt-1", "requires", "requires", 0.9, 0, "imm-vote-k")
					Expect(err).NotTo(HaveOccurred())
					_, err = tx.ExecContext(context.Background(), insert,
						"job-imm-vote-k-1", "src-1", "tgt-1", "relationship", "agree", 0.8, 0, "imm-vote-k")
					Expect(err).NotTo(HaveOccurred(), "a pair holds one row per contribution")
				})

				expectErrorAsTenant(conn, "imm-vote-k", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(), insert,
						"job-imm-vote-k-1", "src-1", "tgt-1", "relationship", "agree", 0.5, 0, "imm-vote-k")
					Expect(err).To(HaveOccurred(), "a second row for the same contribution must be refused")
					Expect(err.Error()).To(ContainSubstring("vote_summaries_pkey"))
				})

				expectErrorAsTenant(conn, "imm-vote-k", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO vote_summaries (job_id, source_id, target_id, consensus, confidence, viability, tenant_id) VALUES ($1, $2, $3, $4, $5, $6, $7)",
						"job-imm-vote-k-1", "src-2", "tgt-2", "agree", 0.8, 0, "imm-vote-k")
					Expect(err).To(HaveOccurred(), "a writer that omits analyzer_name must fail")
					Expect(err.Error()).To(ContainSubstring("analyzer_name"))
				})

				expectErrorAsTenant(conn, "imm-vote-k", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(), insert,
						"job-imm-vote-k-1", "src-3", "tgt-3", "", "agree", 0.8, 0, "imm-vote-k")
					Expect(err).To(HaveOccurred(), "an empty analyzer_name must be refused")
					Expect(err.Error()).To(ContainSubstring("analyzer_name"))
				})

				execAsTenant(conn, "imm-vote-k", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT count(*) FROM vote_summaries WHERE job_id = $1", "job-imm-vote-k-1").Scan(&count)).To(Succeed())
					Expect(count).To(Equal(2), "the refused inserts must leave the two original rows unchanged")
				})
			})
		})

		Context("job stages for completed jobs", func() {
			It("blocks UPDATE and DELETE when parent job is completed", func() {
				setupTenant("imm-stage", "Imm Stage Corp")
				conn := appUserConn()

				execAsTenant(conn, "imm-stage", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'completed', 'setup') ON CONFLICT DO NOTHING",
						"job-imm-stage-1", "imm-stage")
					Expect(err).NotTo(HaveOccurred())
					_, err = tx.ExecContext(context.Background(),
						"INSERT INTO job_stages (job_id, stage_name, status, tenant_id) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING",
						"job-imm-stage-1", "parse", "completed", "imm-stage")
					Expect(err).NotTo(HaveOccurred())
				})

				expectErrorAsTenant(conn, "imm-stage", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"UPDATE job_stages SET status = 'failed' WHERE job_id = $1 AND stage_name = $2",
						"job-imm-stage-1", "parse")
					Expect(err).To(HaveOccurred(), "update job_stage of completed job should be blocked")
					Expect(err.Error()).To(ContainSubstring("completed"))
				})

				expectErrorAsTenant(conn, "imm-stage", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"DELETE FROM job_stages WHERE job_id = $1 AND stage_name = $2",
						"job-imm-stage-1", "parse")
					Expect(err).To(HaveOccurred(), "delete job_stage of completed job should be blocked")
					Expect(err.Error()).To(ContainSubstring("completed"))
				})
			})
		})

		Context("job stage progress", func() {
			insertProgress := func(tx *sql.Tx, tenantID, jobID string, succeeded, failed, done int) error {
				_, err := tx.ExecContext(context.Background(),
					`INSERT INTO job_stage_progress (tenant_id, job_id, stage_name, tasks_total, tasks_done, tasks_succeeded, tasks_failed)
					 VALUES ($1, $2, 'relationship', 10, $5, $3, $4)`,
					tenantID, jobID, succeeded, failed, done)
				return err
			}

			It("hides one tenant's rows from another and lets it update none of them", func() {
				setupTenant("prog-a", "Progress A Corp")
				setupTenant("prog-b", "Progress B Corp")
				conn := appUserConn()

				execAsTenant(conn, "prog-a", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'running', 'setup') ON CONFLICT DO NOTHING",
						"job-prog-a", "prog-a")
					Expect(err).NotTo(HaveOccurred())
					Expect(insertProgress(tx, "prog-a", "job-prog-a", 3, 1, 4)).To(Succeed())
				})

				execAsTenant(conn, "prog-b", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT count(*) FROM job_stage_progress WHERE job_id = $1", "job-prog-a").Scan(&count)).To(Succeed())
					Expect(count).To(Equal(0), "tenant B must see none of tenant A's progress")

					res, err := tx.ExecContext(context.Background(),
						"UPDATE job_stage_progress SET tasks_total = 99 WHERE job_id = $1", "job-prog-a")
					Expect(err).NotTo(HaveOccurred())
					affected, err := res.RowsAffected()
					Expect(err).NotTo(HaveOccurred())
					Expect(affected).To(BeZero(), "tenant B must update none of tenant A's progress")
				})

				execAsTenant(conn, "prog-a", func(tx *sql.Tx) {
					var total int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT tasks_total FROM job_stage_progress WHERE job_id = $1", "job-prog-a").Scan(&total)).To(Succeed())
					Expect(total).To(Equal(10), "the refused update must leave tenant A's row unchanged")
				})
			})

			It("rejects a row whose done count is not succeeded plus failed", func() {
				setupTenant("prog-chk", "Progress Check Corp")
				conn := appUserConn()

				execAsTenant(conn, "prog-chk", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'running', 'setup') ON CONFLICT DO NOTHING",
						"job-prog-chk", "prog-chk")
					Expect(err).NotTo(HaveOccurred())
				})

				expectErrorAsTenant(conn, "prog-chk", func(tx *sql.Tx) {
					err := insertProgress(tx, "prog-chk", "job-prog-chk", 3, 1, 5)
					Expect(err).To(HaveOccurred(), "tasks_done = 5 != 3 + 1 must be refused")
					Expect(err.Error()).To(ContainSubstring("job_stage_progress_done_check"))
				})

				expectErrorAsTenant(conn, "prog-chk", func(tx *sql.Tx) {
					err := insertProgress(tx, "prog-chk", "job-prog-chk", -1, 1, 0)
					Expect(err).To(HaveOccurred(), "a negative count must be refused")
					Expect(err.Error()).To(ContainSubstring("job_stage_progress_tasks_succeeded_check"))
				})

				expectErrorAsTenant(conn, "prog-chk", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						`INSERT INTO job_stage_progress (tenant_id, job_id, stage_name, tasks_total, tasks_done, tasks_failed, failures)
						 VALUES ($1, $2, 'relationship', 10, 1, 1, '{"timeout":{"panel-2":1}}')`, "prog-chk", "job-prog-chk")
					Expect(err).To(HaveOccurred(), "a failure breakdown that is not a JSON array must be refused")
					Expect(err.Error()).To(ContainSubstring("job_stage_progress_failures_check"))
				})

				execAsTenant(conn, "prog-chk", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT count(*) FROM job_stage_progress WHERE job_id = $1", "job-prog-chk").Scan(&count)).To(Succeed())
					Expect(count).To(BeZero(), "the refused inserts must leave no row")
				})
			})

			It("refuses an insert naming another tenant and leaves that tenant's view unchanged", func() {
				setupTenant("prog-x-a", "Progress X A Corp")
				setupTenant("prog-x-b", "Progress X B Corp")
				conn := appUserConn()

				execAsTenant(conn, "prog-x-a", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'running', 'setup') ON CONFLICT DO NOTHING",
						"job-prog-x-a", "prog-x-a")
					Expect(err).NotTo(HaveOccurred())
				})

				expectErrorAsTenant(conn, "prog-x-b", func(tx *sql.Tx) {
					err := insertProgress(tx, "prog-x-a", "job-prog-x-a", 1, 0, 1)
					Expect(err).To(HaveOccurred(), "tenant B must not insert a row for tenant A")
					Expect(err.Error()).To(ContainSubstring("row-level security"))
				})

				execAsTenant(conn, "prog-x-a", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT count(*) FROM job_stage_progress WHERE job_id = $1", "job-prog-x-a").Scan(&count)).To(Succeed())
					Expect(count).To(BeZero(), "the refused cross-tenant insert must leave no row")
				})
			})

			It("refuses a row of its own tenant naming another tenant's job", func() {
				setupTenant("prog-fk-a", "Progress FK A Corp")
				setupTenant("prog-fk-b", "Progress FK B Corp")
				conn := appUserConn()

				execAsTenant(conn, "prog-fk-a", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'running', 'setup') ON CONFLICT DO NOTHING",
						"job-prog-fk-a", "prog-fk-a")
					Expect(err).NotTo(HaveOccurred())
				})

				expectErrorAsTenant(conn, "prog-fk-b", func(tx *sql.Tx) {
					err := insertProgress(tx, "prog-fk-b", "job-prog-fk-a", 1, 0, 1)
					Expect(err).To(HaveOccurred(), "tenant B must not attach a row to tenant A's job")
					Expect(err.Error()).To(ContainSubstring("job_stage_progress_job_tenant_fkey"))
				})

				execAsTenant(conn, "prog-fk-b", func(tx *sql.Tx) {
					var count int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT count(*) FROM job_stage_progress WHERE job_id = $1", "job-prog-fk-a").Scan(&count)).To(Succeed())
					Expect(count).To(BeZero(), "the refused insert must leave no row")
				})
			})

			It("denies TRUNCATE and ALTER TABLE to app_user and keeps the rows", func() {
				setupTenant("prog-trunc", "Progress Trunc Corp")
				conn := appUserConn()

				execAsTenant(conn, "prog-trunc", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'running', 'setup') ON CONFLICT DO NOTHING",
						"job-prog-trunc", "prog-trunc")
					Expect(err).NotTo(HaveOccurred())
					Expect(insertProgress(tx, "prog-trunc", "job-prog-trunc", 3, 1, 4)).To(Succeed())
				})

				_, err := conn.ExecContext(context.Background(), "TRUNCATE TABLE job_stage_progress")
				Expect(err).To(HaveOccurred(), "app_user must not truncate job_stage_progress")
				Expect(err.Error()).To(ContainSubstring("permission denied"))

				_, err = conn.ExecContext(context.Background(), "ALTER TABLE job_stage_progress ADD COLUMN hacked TEXT")
				Expect(err).To(HaveOccurred(), "app_user must not alter job_stage_progress")
				Expect(err.Error()).To(SatisfyAny(
					ContainSubstring("permission denied"),
					ContainSubstring("must be owner"),
				))

				execAsTenant(conn, "prog-trunc", func(tx *sql.Tx) {
					var total, done int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT tasks_total, tasks_done FROM job_stage_progress WHERE job_id = $1", "job-prog-trunc").Scan(&total, &done)).To(Succeed())
					Expect(total).To(Equal(10), "the refused statements must leave the row unchanged")
					Expect(done).To(Equal(4))
				})
			})
		})

		Context("bulk operations with mixed status", func() {
			It("fails entirely when any row is completed (no partial success)", func() {
				setupTenant("imm-bulk", "Imm Bulk Corp")
				conn := appUserConn()

				execAsTenant(conn, "imm-bulk", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
						"job-imm-bulk-pend", "imm-bulk")
					Expect(err).NotTo(HaveOccurred())
					_, err = tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'completed', 'setup') ON CONFLICT DO NOTHING",
						"job-imm-bulk-done", "imm-bulk")
					Expect(err).NotTo(HaveOccurred())
				})

				expectErrorAsTenant(conn, "imm-bulk", func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"UPDATE jobs SET config = '{\"bulk\": true}'")
					Expect(err).To(HaveOccurred(), "bulk update touching completed job should fail entirely")
					Expect(err.Error()).To(ContainSubstring("completed"))
				})

				// Verify no partial success.
				execAsTenant(conn, "imm-bulk", func(tx *sql.Tx) {
					var config sql.NullString
					err := tx.QueryRowContext(context.Background(),
						"SELECT config FROM jobs WHERE job_id = $1", "job-imm-bulk-pend").Scan(&config)
					Expect(err).NotTo(HaveOccurred())
					if config.Valid {
						Expect(config.String).NotTo(ContainSubstring("bulk"),
							"partial update leaked: pending job was modified despite completed job blocking")
					}
				})
			})
		})
	})

	// ===================================================================
	// Threat Model - Tired Admin
	// ===================================================================

	Describe("Threat Model - Tired Admin", func() {
		DescribeTable("blocks a manual fix of a completed job", expectCompletedJobWriteBlocked,
			Entry("resetting it to pending", "tired-reset", "Tired Reset Corp", "job-tired-reset-1",
				"UPDATE jobs SET status = 'pending' WHERE job_id = $1"),
			Entry("DELETE-and-reinsert", "tired-reinst", "Tired Reinsert Corp", "job-tired-reinst-1",
				"DELETE FROM jobs WHERE job_id = $1"),
		)

		It("fails bulk config update when any job is completed", func() {
			setupTenant("tired-bulk", "Tired Bulk Corp")
			conn := appUserConn()

			execAsTenant(conn, "tired-bulk", func(tx *sql.Tx) {
				_, err := tx.ExecContext(context.Background(),
					"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'setup') ON CONFLICT DO NOTHING",
					"job-tired-bulk-1", "tired-bulk")
				Expect(err).NotTo(HaveOccurred())
				_, err = tx.ExecContext(context.Background(),
					"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'completed', 'setup') ON CONFLICT DO NOTHING",
					"job-tired-bulk-2", "tired-bulk")
				Expect(err).NotTo(HaveOccurred())
			})

			expectErrorAsTenant(conn, "tired-bulk", func(tx *sql.Tx) {
				_, err := tx.ExecContext(context.Background(),
					"UPDATE jobs SET config = '{\"global\": true}'")
				Expect(err).To(HaveOccurred(), "bulk config update should fail when any job is completed")
			})
		})

		It("denies TRUNCATE permission to app_user", func() {
			conn := appUserConn()
			_, err := conn.ExecContext(context.Background(), "TRUNCATE TABLE jobs CASCADE")
			Expect(err).To(HaveOccurred(), "app_user should not have TRUNCATE permission")
			Expect(err.Error()).To(ContainSubstring("permission denied"))
		})

		It("denies ALTER TABLE permission to app_user", func() {
			conn := appUserConn()
			_, err := conn.ExecContext(context.Background(), "ALTER TABLE jobs ADD COLUMN hacked TEXT")
			Expect(err).To(HaveOccurred(), "app_user should not have ALTER TABLE permission")
			Expect(err.Error()).To(SatisfyAny(
				ContainSubstring("permission denied"),
				ContainSubstring("must be owner"),
			))
		})

		It("denies DISABLE RLS to app_user", func() {
			conn := appUserConn()
			_, err := conn.ExecContext(context.Background(), "ALTER TABLE jobs DISABLE ROW LEVEL SECURITY")
			Expect(err).To(HaveOccurred(), "app_user should not be able to disable RLS")
			Expect(err.Error()).To(SatisfyAny(
				ContainSubstring("permission denied"),
				ContainSubstring("must be owner"),
			))
		})

		It("denies DISABLE TRIGGER to app_user", func() {
			conn := appUserConn()
			_, err := conn.ExecContext(context.Background(), "ALTER TABLE jobs DISABLE TRIGGER jobs_immutable_update")
			Expect(err).To(HaveOccurred(), "app_user should not be able to disable triggers")
			Expect(err.Error()).To(SatisfyAny(
				ContainSubstring("permission denied"),
				ContainSubstring("must be owner"),
			))
		})

		It("denies COPY TO to app_user", func() {
			conn := appUserConn()
			_, err := conn.ExecContext(context.Background(), "COPY jobs TO '/tmp/exfil.csv' CSV")
			Expect(err).To(HaveOccurred(), "app_user should not have COPY TO permission")
			Expect(err.Error()).To(SatisfyAny(
				ContainSubstring("permission denied"),
				ContainSubstring("superuser"),
				ContainSubstring("pg_read_server_files"),
			))
		})
	})

	// ===================================================================
	// Graph Lifecycle
	// ===================================================================

	Describe("Graph Lifecycle", func() {
		It("auto-creates a graph when a tenant is inserted", func() {
			tenantID := "graph-create"
			setupTenant(tenantID, "Graph Create Corp")

			ctx := context.Background()
			var graphName string
			row := suPool.QueryRow(ctx,
				"SELECT name FROM ag_catalog.ag_graph WHERE name = $1",
				"crosscodex_"+tenantID)
			Expect(row.Scan(&graphName)).To(Succeed())
			Expect(graphName).To(Equal("crosscodex_" + tenantID))
		})

		It("keeps the graph when deleting the tenant is refused", func() {
			tenantID := "graph-keep"
			setupTenant(tenantID, "Graph Keep Corp")
			DeferCleanup(func() {
				stmt, err := dbtest.HardDeleteTenantSQL(tenantID)
				Expect(err).NotTo(HaveOccurred())
				Expect(suPool.Exec(context.Background(), stmt)).To(Succeed())
			})

			ctx := context.Background()
			graphCount := func() int {
				var n int
				Expect(suPool.QueryRow(ctx,
					"SELECT count(*) FROM ag_catalog.ag_graph WHERE name::text = $1",
					"crosscodex_"+tenantID).Scan(&n)).To(Succeed())
				return n
			}
			Expect(graphCount()).To(Equal(1))

			// Tenants refuse hard deletes even for the owner, so there is no
			// graph-drop trigger and the graph must survive.
			err := suPool.Exec(ctx, "DELETE FROM tenants WHERE tenant_id = $1", tenantID)
			Expect(err).To(HaveOccurred())
			Expect(db.IsPgErrorCode(err, "42501")).To(BeTrue(), "got %v", err)
			Expect(err.Error()).To(ContainSubstring("crosscodexd admin tenant delete"))

			var n int
			Expect(suPool.QueryRow(ctx, "SELECT count(*) FROM tenants WHERE tenant_id = $1", tenantID).Scan(&n)).To(Succeed())
			Expect(n).To(Equal(1))
			Expect(graphCount()).To(Equal(1))
		})

		It("returns the correct graph name via tenant_graph_name()", func() {
			conn := appUserConn()
			tenantID := "graph-name-fn"
			setupTenant(tenantID, "Graph Name Corp")

			execAsTenant(conn, tenantID, func(tx *sql.Tx) {
				var name string
				Expect(tx.QueryRowContext(context.Background(),
					"SELECT tenant_graph_name()").Scan(&name)).To(Succeed())
				Expect(name).To(Equal("crosscodex_" + tenantID))
			})
		})

		It("rejects mismatched graph names via assert_tenant_graph()", func() {
			conn := appUserConn()
			tenantID := "graph-assert"
			setupTenant(tenantID, "Graph Assert Corp")

			expectErrorAsTenant(conn, tenantID, func(tx *sql.Tx) {
				_, err := tx.ExecContext(context.Background(),
					"SELECT assert_tenant_graph($1)", "wrong_graph_name")
				Expect(err).To(HaveOccurred(), "assert_tenant_graph with wrong name should fail")
				Expect(err.Error()).To(ContainSubstring("does not match"))
			})
		})
	})

	// ===================================================================
	// TenantPool
	// ===================================================================

	Describe("TenantPool", func() {
		It("sets app.current_tenant via Begin", func() {
			tenantID := "tpool-tenant"
			setupTenant(tenantID, "TPool Tenant Corp")

			pool, err := db.NewPool(db.PoolConfig{
				DSN:          appUserDSN(),
				MaxOpenConns: 2,
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.Close)

			tp := db.NewTenantPool(pool)
			ctx, err := tenant.WithTenant(context.Background(), tenantID)
			Expect(err).NotTo(HaveOccurred())

			tx, err := tp.Begin(ctx)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(tx.Rollback)

			row := tx.QueryRow(context.Background(), "SELECT current_setting('app.current_tenant', true)")
			var got string
			Expect(row.Scan(&got)).To(Succeed())
			Expect(got).To(Equal(tenantID))
		})

		It("sets app.current_user via Begin when user is in context", func() {
			tenantID := "tpool-user"
			userID := "test-alice"
			setupTenant(tenantID, "TPool User Corp")

			pool, err := db.NewPool(db.PoolConfig{
				DSN:          appUserDSN(),
				MaxOpenConns: 2,
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.Close)

			tp := db.NewTenantPool(pool)
			ctx, err := tenant.WithTenant(context.Background(), tenantID)
			Expect(err).NotTo(HaveOccurred())
			ctx = tenant.WithUser(ctx, userID)

			tx, err := tp.Begin(ctx)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(tx.Rollback)

			row := tx.QueryRow(context.Background(), "SELECT current_setting('app.current_user', true)")
			var got string
			Expect(row.Scan(&got)).To(Succeed())
			Expect(got).To(Equal(userID))
		})

		It("enforces RLS isolation via context propagation", func() {
			tenantA := "ctx-prop-alpha"
			tenantB := "ctx-prop-bravo"
			setupTenant(tenantA, "Context Prop Alpha")
			setupTenant(tenantB, "Context Prop Bravo")

			jobA := dbtest.TestID("ctx-prop-a")
			jobB := dbtest.TestID("ctx-prop-b")
			DeferCleanup(func() { cleanupJobs(jobA, jobB) })

			pool, err := db.NewPool(db.PoolConfig{
				DSN:          appUserDSN(),
				MaxOpenConns: 2,
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.Close)

			tp := db.NewTenantPool(pool)

			// Insert a job as tenant A.
			ctxA, err := tenant.WithTenant(context.Background(), tenantA)
			Expect(err).NotTo(HaveOccurred())

			txA, err := tp.Begin(ctxA)
			Expect(err).NotTo(HaveOccurred())
			err = txA.Exec(context.Background(),
				"INSERT INTO jobs (tenant_id, job_id, created_by, status) VALUES ($1, $2, $3, $4)",
				tenantA, jobA, "test-user", "pending")
			Expect(err).NotTo(HaveOccurred())
			Expect(txA.Commit()).To(Succeed())

			// Insert a job as tenant B.
			ctxB, err := tenant.WithTenant(context.Background(), tenantB)
			Expect(err).NotTo(HaveOccurred())

			txB, err := tp.Begin(ctxB)
			Expect(err).NotTo(HaveOccurred())
			err = txB.Exec(context.Background(),
				"INSERT INTO jobs (tenant_id, job_id, created_by, status) VALUES ($1, $2, $3, $4)",
				tenantB, jobB, "test-user", "pending")
			Expect(err).NotTo(HaveOccurred())
			Expect(txB.Commit()).To(Succeed())

			// Query as tenant A -- should see only A's job.
			txA2, err := tp.Begin(ctxA)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(txA2.Rollback)

			rows, err := txA2.Query(context.Background(),
				"SELECT job_id, tenant_id FROM jobs WHERE job_id IN ($1, $2)",
				jobA, jobB)
			Expect(err).NotTo(HaveOccurred())
			defer rows.Close()

			var found []string
			for rows.Next() {
				var id, tid string
				Expect(rows.Scan(&id, &tid)).To(Succeed())
				Expect(tid).To(Equal(tenantA), "RLS leaked: got tenant_id=%q in tenant A's query")
				found = append(found, id)
			}
			Expect(rows.Err()).NotTo(HaveOccurred())
			Expect(found).To(ConsistOf(jobA))
		})

		// The jobs policy limits a set app.current_user to the jobs it
		// created; Begin leaves the user unset only for an admin of the
		// context's tenant. These run as app_user, the restricted role.
		Describe("job scope of users and admins", func() {
			const (
				tenantID = "job-scope-alpha"
				otherID  = "job-scope-bravo"
			)
			var (
				tp                     db.TenantConnection
				aliceJob, bobJob, uJob string
			)
			scoped := func(user string, id *authn.Identity) context.Context {
				ctx, err := tenant.WithTenant(context.Background(), tenantID)
				Expect(err).NotTo(HaveOccurred())
				ctx = tenant.WithUser(ctx, user)
				if id != nil {
					ctx = authn.WithIdentity(ctx, id)
				}
				return ctx
			}
			admin := &authn.Identity{TenantID: tenantID, Subject: "carol", Roles: []string{authn.RoleAdmin}}
			reviewer := &authn.Identity{TenantID: tenantID, Subject: "bob", Roles: []string{authn.RoleReviewer}}
			visible := func(ctx context.Context) []string {
				tx, err := tp.Begin(ctx)
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = tx.Rollback() }()
				rows, err := tx.Query(context.Background(),
					"SELECT job_id FROM jobs WHERE job_id IN ($1, $2, $3)", aliceJob, bobJob, uJob)
				Expect(err).NotTo(HaveOccurred())
				defer rows.Close()
				var ids []string
				for rows.Next() {
					var id string
					Expect(rows.Scan(&id)).To(Succeed())
					ids = append(ids, id)
				}
				Expect(rows.Err()).NotTo(HaveOccurred())
				return ids
			}
			// stored reads a job's tenant and status as the superuser.
			stored := func(jobID string) (string, string) {
				var tid, status string
				Expect(suPool.QueryRow(context.Background(),
					"SELECT tenant_id, status FROM jobs WHERE job_id = $1", jobID).Scan(&tid, &status)).To(Succeed())
				return tid, status
			}

			BeforeEach(func() {
				setupTenant(tenantID, "Job Scope Alpha")
				setupTenant(otherID, "Job Scope Bravo")
				aliceJob = dbtest.TestID("scope-alice")
				bobJob = dbtest.TestID("scope-bob")
				uJob = dbtest.TestID("scope-other")
				DeferCleanup(func() { cleanupJobs(aliceJob, bobJob, uJob) })

				pool, err := db.NewPool(db.PoolConfig{DSN: appUserDSN(), MaxOpenConns: 2})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(pool.Close)
				tp = db.NewTenantPool(pool)

				insert := func(tid, jobID, creator string) {
					ctx, err := tenant.WithTenant(context.Background(), tid)
					Expect(err).NotTo(HaveOccurred())
					tx, err := tp.Begin(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(tx.Exec(context.Background(),
						"INSERT INTO jobs (tenant_id, job_id, created_by, status) VALUES ($1, $2, $3, 'pending')",
						tid, jobID, creator)).To(Succeed())
					Expect(tx.Commit()).To(Succeed())
				}
				insert(tenantID, aliceJob, "alice")
				insert(tenantID, bobJob, "bob")
				insert(otherID, uJob, "carol")
			})

			It("shows an admin every job of its tenant and none of another tenant's", func() {
				Expect(visible(scoped("carol", admin))).To(ConsistOf(aliceJob, bobJob))
			})

			It("shows a non-admin only the jobs it created", func() {
				Expect(visible(scoped("bob", reviewer))).To(ConsistOf(bobJob))
				Expect(visible(scoped("bob", nil))).To(ConsistOf(bobJob))
			})

			It("keeps an admin identity of another tenant to its own jobs", func() {
				foreign := &authn.Identity{TenantID: otherID, Subject: "bob", Roles: []string{authn.RoleAdmin}}
				Expect(visible(scoped("bob", foreign))).To(ConsistOf(bobJob))
			})

			It("lets an admin cancel another user's job of its tenant", func() {
				tx, err := tp.Begin(scoped("carol", admin))
				Expect(err).NotTo(HaveOccurred())
				Expect(tx.Exec(context.Background(),
					"UPDATE jobs SET status = 'cancelled' WHERE job_id = $1", aliceJob)).To(Succeed())
				Expect(tx.Commit()).To(Succeed())
				_, status := stored(aliceJob)
				Expect(status).To(Equal("cancelled"))
			})

			It("leaves another user's job unchanged when a non-admin updates it", func() {
				tx, err := tp.Begin(scoped("bob", reviewer))
				Expect(err).NotTo(HaveOccurred())
				rows, err := tx.Query(context.Background(),
					"UPDATE jobs SET status = 'cancelled' WHERE job_id = $1 RETURNING job_id", aliceJob)
				Expect(err).NotTo(HaveOccurred())
				Expect(rows.Next()).To(BeFalse(), "a non-admin updated a job it did not create")
				rows.Close()
				Expect(tx.Commit()).To(Succeed())
				_, status := stored(aliceJob)
				Expect(status).To(Equal("pending"))
			})

			It("refuses an admin moving a job of its tenant to another tenant, and leaves it unchanged", func() {
				tx, err := tp.Begin(scoped("carol", admin))
				Expect(err).NotTo(HaveOccurred())
				err = tx.Exec(context.Background(),
					"UPDATE jobs SET tenant_id = $1 WHERE job_id = $2", otherID, aliceJob)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("row-level security"))
				_ = tx.Rollback()
				tid, status := stored(aliceJob)
				Expect(tid).To(Equal(tenantID))
				Expect(status).To(Equal("pending"))
			})

			It("leaves another tenant's job unchanged when an admin updates it", func() {
				tx, err := tp.Begin(scoped("carol", admin))
				Expect(err).NotTo(HaveOccurred())
				rows, err := tx.Query(context.Background(),
					"UPDATE jobs SET created_by = 'carol' WHERE job_id = $1 RETURNING job_id", uJob)
				Expect(err).NotTo(HaveOccurred())
				Expect(rows.Next()).To(BeFalse(), "an admin updated another tenant's job")
				rows.Close()
				_ = tx.Rollback()
				tid, _ := stored(uJob)
				Expect(tid).To(Equal(otherID))
			})
		})

		It("rejects invalid tenant IDs", func() {
			pool, err := db.NewPool(db.PoolConfig{
				DSN:          appUserDSN(),
				MaxOpenConns: 2,
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.Close)

			tp := db.NewTenantPool(pool)

			// WithTenant should reject invalid IDs.
			_, wtErr := tenant.WithTenant(context.Background(), "BAD!")
			Expect(wtErr).To(HaveOccurred())

			// A bare context should be rejected by TenantPool.Begin.
			_, beginErr := tp.Begin(context.Background())
			Expect(errors.Is(beginErr, db.ErrTenantRequired)).To(BeTrue())
		})
	})

	// ===================================================================
	// dbtest.SetRolePassword guard (it interpolates the password)
	// ===================================================================

	Describe("dbtest.SetRolePassword", func() {
		DescribeTable("refuses a non-hex password without running ALTER ROLE",
			func(password, want string) {
				err := dbtest.SetRolePassword(context.Background(), suDSN, "app_user", password)
				Expect(err).To(MatchError(ContainSubstring(want)))
				Expect(err.Error()).To(ContainSubstring("dbtest.NewRolePassword"))

				// app_user still authenticates with this run's password, so no
				// ALTER ROLE ran.
				Expect(appUserConn().PingContext(context.Background())).To(Succeed())
			},
			Entry("an empty password", "", "refusing an empty password"),
			Entry("a single quote", "ab'cd", "refusing a non-hex password"),
			Entry("a statement break", "00'; ALTER ROLE app_user NOLOGIN; --", "refusing a non-hex password"),
			Entry("non-hex letters", "zz11", "refusing a non-hex password"),
			Entry("odd-length hex", "abc", "refusing a non-hex password"),
		)
	})

	// ===================================================================
	// Role Isolation
	// ===================================================================

	Describe("Role Isolation", func() {
		// --- Positive: app_user can do its job ---
		Context("app_user positive capabilities", func() {
			It("can query relational data with tenant context", func() {
				tenantID := "role-appuser-dml"
				setupTenant(tenantID, "AppUser DML Corp")
				conn := appUserConn()

				execAsTenant(conn, tenantID, func(tx *sql.Tx) {
					_, err := tx.ExecContext(context.Background(),
						"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'pending', 'test') ON CONFLICT DO NOTHING",
						"job-role-dml-1", tenantID)
					Expect(err).NotTo(HaveOccurred())

					var count int
					Expect(tx.QueryRowContext(context.Background(),
						"SELECT count(*) FROM jobs WHERE job_id = $1", "job-role-dml-1").Scan(&count)).To(Succeed())
					Expect(count).To(Equal(1))
				})
			})
		})

		// --- Positive: graph_user can do its job ---
		Context("graph_user positive capabilities", func() {
			It("can query ag_catalog.ag_graph", func() {
				tenantID := "role-graphcat"
				setupTenant(tenantID, "Graph Catalog Corp")
				conn := graphUserConn()

				var count int
				err := conn.QueryRowContext(context.Background(),
					"SELECT count(*) FROM ag_catalog.ag_graph WHERE name = $1",
					"crosscodex_"+tenantID).Scan(&count)
				Expect(err).NotTo(HaveOccurred())
				Expect(count).To(Equal(1))
			})

			It("can access per-tenant graph schema tables", func() {
				tenantID := "role-graphschema"
				setupTenant(tenantID, "Graph Schema Corp")
				conn := graphUserConn()

				schemaName := "crosscodex_" + tenantID
				query := fmt.Sprintf(
					"SELECT count(*) FROM %s._ag_label_vertex", pgx.Identifier{schemaName}.Sanitize())
				var count int
				Expect(conn.QueryRowContext(context.Background(), query).Scan(&count)).To(Succeed())
			})
		})

		// --- Negative: app_user blocked from graph layer ---
		Context("app_user blocked from graph layer", func() {
			It("cannot read ag_catalog", func() {
				conn := appUserConn()
				_, err := conn.ExecContext(context.Background(), "SELECT count(*) FROM ag_catalog.ag_graph")
				Expect(err).To(HaveOccurred(), "app_user should not be able to read ag_catalog.ag_graph")
				Expect(err.Error()).To(ContainSubstring("permission denied"))
			})

			It("cannot read per-tenant graph schema tables", func() {
				tenantID := "role-appgraph"
				setupTenant(tenantID, "AppGraph Corp")
				conn := appUserConn()

				schemaName := "crosscodex_" + tenantID
				query := fmt.Sprintf(
					"SELECT count(*) FROM %s._ag_label_vertex", pgx.Identifier{schemaName}.Sanitize())
				_, err := conn.ExecContext(context.Background(), query)
				Expect(err).To(HaveOccurred(), "app_user should not be able to read graph schema")
				Expect(err.Error()).To(ContainSubstring("permission denied"))
			})

			It("cannot call ag_catalog.cypher()", func() {
				tenantID := "role-appnocypher"
				setupTenant(tenantID, "AppNoCypher Corp")
				conn := appUserConn()

				query := fmt.Sprintf(
					"SELECT * FROM ag_catalog.cypher('crosscodex_%s', $$ MATCH (n) RETURN n $$) AS (v agtype)",
					tenantID)
				_, err := conn.ExecContext(context.Background(), query)
				Expect(err).To(HaveOccurred(), "app_user should not be able to call ag_catalog.cypher()")
				Expect(err.Error()).To(ContainSubstring("permission denied"))
			})

			It("cannot call ag_catalog.create_graph()", func() {
				conn := appUserConn()
				_, err := conn.ExecContext(context.Background(), "SELECT ag_catalog.create_graph('rogue_graph')")
				Expect(err).To(HaveOccurred(), "app_user should not be able to call ag_catalog.create_graph()")
				Expect(err.Error()).To(ContainSubstring("permission denied"))
			})
		})

		// --- Negative: graph_user blocked from relational layer ---
		Context("graph_user blocked from relational layer", func() {
			It("cannot read tenants table", func() {
				conn := graphUserConn()
				_, err := conn.ExecContext(context.Background(), "SELECT count(*) FROM tenants")
				Expect(err).To(HaveOccurred(), "graph_user should not be able to read tenants table")
				Expect(err.Error()).To(ContainSubstring("permission denied"))
			})

			It("cannot read jobs table", func() {
				conn := graphUserConn()
				_, err := conn.ExecContext(context.Background(), "SELECT count(*) FROM jobs")
				Expect(err).To(HaveOccurred(), "graph_user should not be able to read jobs table")
				Expect(err.Error()).To(ContainSubstring("permission denied"))
			})

			It("cannot insert into tenants table", func() {
				conn := graphUserConn()
				_, err := conn.ExecContext(context.Background(),
					"INSERT INTO tenants (tenant_id, display_name) VALUES ('rogue-tenant', 'Rogue Corp')")
				Expect(err).To(HaveOccurred(), "graph_user should not be able to insert into tenants")
				Expect(err.Error()).To(ContainSubstring("permission denied"))
			})

			It("cannot truncate relational tables", func() {
				conn := graphUserConn()
				_, err := conn.ExecContext(context.Background(), "TRUNCATE TABLE jobs CASCADE")
				Expect(err).To(HaveOccurred(), "graph_user should not be able to truncate jobs")
				Expect(err.Error()).To(ContainSubstring("permission denied"))
			})

			It("cannot alter relational tables", func() {
				conn := graphUserConn()
				_, err := conn.ExecContext(context.Background(), "ALTER TABLE jobs ADD COLUMN hacked TEXT")
				Expect(err).To(HaveOccurred(), "graph_user should not be able to alter relational tables")
				Expect(err.Error()).To(SatisfyAny(
					ContainSubstring("permission denied"),
					ContainSubstring("must be owner"),
				))
			})
		})
	})

	// ===================================================================
	// Telemetry
	// ===================================================================

	Describe("Telemetry", func() {
		It("emits spans and metrics for pool operations", func() {
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { tp.Shutdown(context.Background()) }) //nolint:errcheck

			tracer := tp.TracerProvider().Tracer("crosscodex/pkg/db/test")
			meter := tp.MeterProvider().Meter("crosscodex/pkg/db/test")

			pool, err := db.NewPool(db.PoolConfig{
				DSN:          appUserDSN(),
				MaxOpenConns: 2,
			}, db.WithTelemetry(tracer, meter))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.Close)

			ctx := context.Background()

			// Exercise Query
			rows, err := pool.Query(ctx, "SELECT 1")
			Expect(err).NotTo(HaveOccurred())
			rows.Close()

			// Exercise QueryRow
			row := pool.QueryRow(ctx, "SELECT 1")
			var dummy int
			_ = row.Scan(&dummy)

			// Exercise Exec
			Expect(pool.Exec(ctx, "SELECT 1")).To(Succeed())

			// Exercise Begin + Commit
			tx, err := pool.Begin(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(tx.Commit()).To(Succeed())

			// Exercise Health
			_, err = pool.Health(ctx)
			Expect(err).NotTo(HaveOccurred())

			// Assert spans
			spans := tp.GetSpans()
			for _, name := range []string{"db.Query", "db.QueryRow", "db.Exec", "db.Begin", "db.Health"} {
				Expect(telemetrytest.FindSpan(spans, name)).NotTo(BeNil(), "expected span %q not found", name)
			}

			// Assert metrics
			rm := tp.GetMetrics()

			qm := telemetrytest.FindMetric(rm, "db.queries.total")
			Expect(qm).NotTo(BeNil(), "metric db.queries.total not found")
			qv, err := telemetrytest.CounterValue(qm)
			Expect(err).NotTo(HaveOccurred())
			Expect(qv).To(BeNumerically(">=", int64(3)))

			tm := telemetrytest.FindMetric(rm, "db.transactions.total")
			Expect(tm).NotTo(BeNil(), "metric db.transactions.total not found")
			tv, err := telemetrytest.CounterValue(tm)
			Expect(err).NotTo(HaveOccurred())
			Expect(tv).To(BeNumerically(">=", int64(1)))

			lm := telemetrytest.FindMetric(rm, "db.query.duration_ms")
			Expect(lm).NotTo(BeNil(), "metric db.query.duration_ms not found")
			lc, err := telemetrytest.HistogramCount(lm)
			Expect(err).NotTo(HaveOccurred())
			Expect(lc).To(BeNumerically(">=", int64(2)))

			gm := telemetrytest.FindMetric(rm, "db.pool.open_connections")
			Expect(gm).NotTo(BeNil(), "metric db.pool.open_connections not found")
			gv, err := telemetrytest.GaugeValue(gm)
			Expect(err).NotTo(HaveOccurred())
			Expect(gv).To(BeNumerically(">=", int64(0)))
		})

		It("emits db.TenantBegin span with tenant.id attribute", func() {
			setupTenant("telemetry-tenant", "Telemetry Tenant")

			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { tp.Shutdown(context.Background()) }) //nolint:errcheck

			// WARNING: mutates global TracerProvider. Must NOT run in parallel.
			prev := otel.GetTracerProvider()
			otel.SetTracerProvider(tp.TracerProvider())
			DeferCleanup(func() { otel.SetTracerProvider(prev) })

			pool, err := db.NewPool(db.PoolConfig{
				DSN:          appUserDSN(),
				MaxOpenConns: 2,
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.Close)

			tenantPool := db.NewTenantPool(pool)

			tenantCtx, err := tenant.WithTenant(context.Background(), "telemetry-tenant")
			Expect(err).NotTo(HaveOccurred())

			tx, err := tenantPool.Begin(tenantCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(tx.Commit()).To(Succeed())

			spans := tp.GetSpans()
			s := telemetrytest.FindSpan(spans, "db.TenantBegin")
			Expect(s).NotTo(BeNil(), "expected span db.TenantBegin not found")

			val, ok := telemetrytest.SpanAttribute(s, "tenant.id")
			Expect(ok).To(BeTrue(), "span db.TenantBegin missing tenant.id attribute")
			Expect(val.AsString()).To(Equal("telemetry-tenant"))
		})
	})
})
