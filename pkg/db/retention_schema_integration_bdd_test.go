//go:build integration

package db_test

import (
	"context"
	"database/sql"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/db/dbtest"
)

// RetentionSchema specs cover:
//  1. Immutability trigger blocks DELETE of completed jobs as app_user
//     (not a member of retention_purge).
//  2. As purge_user (member of retention_purge), DELETE of a completed job
//     succeeds without any SET LOCAL — role membership is engine-enforced.
//  3. NEGATIVE: app_user cannot escalate via SET ROLE retention_purge.
//  4. retention_holds table is present and its partial unique indexes on
//     active names are enforced: per tenant, and among
//     global holds.
//
// The suite entry point (RunSpecs) is provided by TestDBIntegrationBDD in
// db_integration_bdd_test.go; do not add another one here.
var _ = Describe("Retention Schema", Ordered, func() {

	var purgeConn *sql.DB

	BeforeAll(func() {
		if suPool == nil {
			Skip("TEST_DATABASE_DSN not set — run: task test:integration")
		}
		// Set purge_user to this run's password so we can open a connection as it.
		// Scoped here to avoid touching the shared harness.
		purgePassword, err := dbtest.RolePassword(dbtest.PurgeUserPasswordEnv)
		Expect(err).NotTo(HaveOccurred(), "purge_user password")
		Expect(dbtest.SetRolePassword(context.Background(), suDSN, "purge_user", purgePassword)).To(Succeed(), "set purge_user password")

		purgeDSN, err := dbtest.RoleDSN(suDSN, "purge_user", purgePassword)
		Expect(err).NotTo(HaveOccurred(), "purge_user DSN")
		purgeConn, err = sql.Open("pgx", purgeDSN)
		Expect(err).NotTo(HaveOccurred(), "open purge_user connection")
	})

	AfterAll(func() {
		if purgeConn != nil {
			purgeConn.Close()
		}
		// Drop the tenants these specs provision. HardDeleteTenantSQL also drops
		// the per-tenant graph schema owned by graph_user — otherwise those
		// schemas leak and later block 001.down's DROP ROLE graph_user (2BP01).
		// Best-effort, mirroring the tenant cleanup in db_integration_bdd_test.go.
		if suPool != nil {
			ctx := context.Background()
			for _, tenantID := range []string{"ret-block", "ret-purge"} {
				stmt, err := dbtest.HardDeleteTenantSQL(tenantID)
				Expect(err).NotTo(HaveOccurred())
				_ = suPool.Exec(ctx, stmt)
			}
		}
	})

	// -----------------------------------------------------------------------
	// Blocked delete (app_user is not a member of retention_purge)
	// -----------------------------------------------------------------------

	Describe("Immutability trigger — completed job delete as app_user", func() {
		It("blocks DELETE of a completed job when the session is not a member of retention_purge", func() {
			setupTenant("ret-block", "Ret Block Corp")
			conn := appUserConn()
			DeferCleanup(func() { cleanupJobs("job-ret-block-1") })

			execAsTenant(conn, "ret-block", func(tx *sql.Tx) {
				_, err := tx.ExecContext(context.Background(),
					"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'completed', 'setup') ON CONFLICT DO NOTHING",
					"job-ret-block-1", "ret-block")
				Expect(err).NotTo(HaveOccurred())
			})

			expectErrorAsTenant(conn, "ret-block", func(tx *sql.Tx) {
				_, err := tx.ExecContext(context.Background(),
					"DELETE FROM jobs WHERE job_id = $1", "job-ret-block-1")
				Expect(err).To(HaveOccurred(), "delete of completed job without retention_purge membership must be blocked")
				Expect(db.IsPgErrorCode(err, "23001")).To(BeTrue(),
					"expected restrict_violation (23001), got: %v", err)
			})
		})
	})

	// -----------------------------------------------------------------------
	// Sanctioned delete (purge_user is a member of retention_purge)
	// -----------------------------------------------------------------------

	Describe("Sanctioned purge — role-based carve-out", func() {
		It("allows DELETE of a completed job when the session is purge_user (member of retention_purge)", func() {
			setupTenant("ret-purge", "Ret Purge Corp")
			conn := appUserConn()
			DeferCleanup(func() { cleanupJobs("job-ret-purge-1") })

			execAsTenant(conn, "ret-purge", func(tx *sql.Tx) {
				_, err := tx.ExecContext(context.Background(),
					"INSERT INTO jobs (job_id, tenant_id, status, created_by) VALUES ($1, $2, 'completed', 'setup') ON CONFLICT DO NOTHING",
					"job-ret-purge-1", "ret-purge")
				Expect(err).NotTo(HaveOccurred())
			})

			// Delete as purge_user — no SET LOCAL; the trigger's pg_has_role
			// check passes because purge_user is a member of retention_purge.
			execAsTenant(purgeConn, "ret-purge", func(tx *sql.Tx) {
				_, err := tx.ExecContext(context.Background(),
					"DELETE FROM jobs WHERE job_id = $1", "job-ret-purge-1")
				Expect(err).NotTo(HaveOccurred(),
					"purge_user (member of retention_purge) must be allowed to delete completed jobs")
			})

			// Verify the row is gone.
			execAsTenant(conn, "ret-purge", func(tx *sql.Tx) {
				var count int
				Expect(tx.QueryRowContext(context.Background(),
					"SELECT count(*) FROM jobs WHERE job_id = $1", "job-ret-purge-1").Scan(&count)).To(Succeed())
				Expect(count).To(Equal(0), "completed job must be absent after purge")
			})
		})
	})

	// -----------------------------------------------------------------------
	// NEGATIVE: app_user cannot escalate to retention_purge
	// -----------------------------------------------------------------------

	Describe("Privilege escalation — SET ROLE retention_purge as app_user", func() {
		It("fails: app_user is not a member of retention_purge so SET ROLE is rejected by the engine", func() {
			conn := appUserConn()
			ctx := context.Background()
			tx, err := conn.BeginTx(ctx, nil)
			Expect(err).NotTo(HaveOccurred(), "BeginTx for escalation attempt")
			defer tx.Rollback() //nolint:errcheck

			_, err = tx.ExecContext(ctx, "SET ROLE retention_purge")
			Expect(err).To(HaveOccurred(),
				"SET ROLE retention_purge as app_user must be rejected (not a member)")
		})
	})

	// -----------------------------------------------------------------------
	// retention_holds table
	// -----------------------------------------------------------------------

	Describe("retention_holds table", func() {
		It("exists and enforces partial unique index on name WHERE released_at IS NULL", func() {
			ctx := context.Background()

			DeferCleanup(func() {
				_ = suPool.Exec(ctx, "DELETE FROM retention_holds WHERE name = 'hold-test-alpha'")
			})

			// Insert an active hold.
			err := suPool.Exec(ctx,
				`INSERT INTO retention_holds (id, name, created_at, created_by)
				 VALUES (gen_random_uuid(), 'hold-test-alpha', now(), 'test-runner')`)
			Expect(err).NotTo(HaveOccurred(), "insert active retention hold")

			// Duplicate active name must violate the partial unique index.
			err = suPool.Exec(ctx,
				`INSERT INTO retention_holds (id, name, created_at, created_by)
				 VALUES (gen_random_uuid(), 'hold-test-alpha', now(), 'test-runner')`)
			Expect(err).To(HaveOccurred(), "duplicate active hold name must be rejected by partial unique index")
			Expect(db.IsPgErrorCode(err, "23505")).To(BeTrue(),
				"expected unique_violation (23505), got: %v", err)

			// A released hold with the same name is allowed (released_at IS NOT NULL
			// falls outside the partial index predicate).
			err = suPool.Exec(ctx,
				`INSERT INTO retention_holds (id, name, created_at, created_by, released_at, released_by)
				 VALUES (gen_random_uuid(), 'hold-test-alpha', now(), 'test-runner', now(), 'test-runner')`)
			Expect(err).NotTo(HaveOccurred(), "released hold with same name must bypass the partial unique index")
		})

		// Active hold names are scoped to the tenant, so one tenant
		// can neither learn nor block another's names. These run as app_user.
		Describe("active hold names per tenant", func() {
			const name = "hold-test-per-tenant"
			insertAs := func(conn *sql.DB, tenantID string) error {
				ctx := context.Background()
				tx, err := conn.BeginTx(ctx, nil)
				Expect(err).NotTo(HaveOccurred())
				defer tx.Rollback() //nolint:errcheck
				_, err = tx.ExecContext(ctx, "SELECT set_config('app.current_tenant', $1, true)", tenantID)
				Expect(err).NotTo(HaveOccurred())
				if _, err = tx.ExecContext(ctx,
					`INSERT INTO retention_holds (name, tenant_id, created_by) VALUES ($1, $2, 'test-runner')`,
					name, tenantID); err != nil {
					return err
				}
				return tx.Commit()
			}
			activeCount := func(tenantID string) int {
				var n int
				Expect(suPool.QueryRow(context.Background(),
					"SELECT count(*) FROM retention_holds WHERE name = $1 AND tenant_id = $2 AND released_at IS NULL",
					name, tenantID).Scan(&n)).To(Succeed())
				return n
			}

			BeforeEach(func() {
				DeferCleanup(func() {
					_ = suPool.Exec(context.Background(), "DELETE FROM retention_holds WHERE name = $1", name)
				})
			})

			It("lets two tenants each hold an active hold of the same name", func() {
				conn := appUserConn()
				Expect(insertAs(conn, "hold-name-alpha")).To(Succeed())
				Expect(insertAs(conn, "hold-name-bravo")).To(Succeed())
				Expect(activeCount("hold-name-alpha")).To(Equal(1))
				Expect(activeCount("hold-name-bravo")).To(Equal(1))
			})

			It("refuses a second active hold of the same name in one tenant and stores nothing", func() {
				conn := appUserConn()
				Expect(insertAs(conn, "hold-name-alpha")).To(Succeed())
				err := insertAs(conn, "hold-name-alpha")
				Expect(err).To(HaveOccurred())
				Expect(db.IsPgErrorCode(err, "23505")).To(BeTrue(), "expected unique_violation (23505), got: %v", err)
				Expect(err.Error()).To(ContainSubstring("retention_holds_tenant_name_active_uidx"))
				Expect(activeCount("hold-name-alpha")).To(Equal(1))
			})
		})
	})
})
