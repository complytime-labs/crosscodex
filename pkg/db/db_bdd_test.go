//go:build !integration

package db_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/complytime-labs/crosscodex/internal/testspecs"
	"github.com/complytime-labs/crosscodex/pkg/db"
)

func TestDBBDD(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Database Package BDD Suite")
}

// Redirect slog output to GinkgoWriter so log noise only appears on failure.
// NOTE: Uses BeforeEach (not BeforeSuite) to avoid conflicts with
// SynchronizedBeforeSuite in the integration BDD file when building
// with -tags integration.
var _ = BeforeEach(func() { DeferCleanup(testspecs.RedirectLogsToGinkgo()) })

var _ = Describe("Database Package", Ordered, func() {

	BeforeAll(func() {
		testspecs.LogTestProgress("Starting Database Package BDD test suite")
	})

	AfterAll(func() {
		testspecs.LogTestProgress("Database Package BDD test suite completed")
	})

	// =================================================================
	// LEVEL 1: BEHAVIORAL SPECIFICATIONS
	// These specs test the "why" - what business behaviors the db package supports
	// =================================================================

	Describe("Connection Pool Behaviors", func() {
		Context("when protecting credentials in error paths", func() {
			It("never leaks database passwords in connection errors", func() {
				By("attempting to connect with a password-bearing DSN to an unreachable host")
				password := "s3cret-passw0rd!"
				dsn := "postgres://admin:" + password + "@unreachable-host:5432/mydb?sslmode=disable" // DevSkim: ignore DS162092 - test fixture

				_, err := db.NewPool(db.PoolConfig{DSN: dsn})
				Expect(err).To(HaveOccurred())

				By("verifying the password is absent from the error message")
				errMsg := err.Error()
				Expect(errMsg).NotTo(ContainSubstring(password))

				By("verifying the error contains a redaction marker")
				Expect(errMsg).To(ContainSubstring("REDACTED"))
			})

			It("rejects syntactically invalid DSNs with a clear error", func() {
				By("passing a non-URI, non-keyword=value DSN")
				_, err := db.NewPool(db.PoolConfig{DSN: "not-a-valid-dsn"})
				Expect(err).To(HaveOccurred())
			})
		})

		Context("when configuring pool parameters", func() {
			It("constructs a pool configuration from discrete parameters", func() {
				By("creating a config with explicit values")
				cfg := db.NewPoolConfigFrom(
					"postgres://localhost/test",       // DevSkim: ignore DS162092 - test fixture
					"postgres://localhost/test_graph", // DevSkim: ignore DS162092 - test fixture
					20, "require", []string{"age", "vector"},
				)

				By("verifying all fields are populated correctly")
				Expect(cfg.DSN).To(Equal("postgres://localhost/test"))            // DevSkim: ignore DS162092 - test fixture
				Expect(cfg.GraphDSN).To(Equal("postgres://localhost/test_graph")) // DevSkim: ignore DS162092 - test fixture
				Expect(cfg.MaxOpenConns).To(Equal(20))
				Expect(cfg.SSLMode).To(Equal("require"))
				Expect(cfg.Extensions).To(HaveLen(2))
				Expect(cfg.Extensions).To(ConsistOf("age", "vector"))
			})

			It("applies functional options to override defaults", func() {
				By("creating a pool config with custom idle conns via option")
				cfg := db.PoolConfig{
					DSN:          "postgres://admin:pass@unreachable-host:5432/mydb?sslmode=disable", // DevSkim: ignore DS162092 - test fixture
					MaxOpenConns: 10,
				}

				// WithMaxIdleConns and WithConnMaxLifetime are exported options;
				// we verify they compile and don't panic when applied to NewPool.
				// Actual connection will fail (unreachable host), but options are applied.
				_, err := db.NewPool(cfg, db.WithMaxIdleConns(10), db.WithConnMaxLifetime(5*time.Minute))
				Expect(err).To(HaveOccurred()) // unreachable host
			})
		})
	})

	// Tenant context propagation (WithTenant, FromContext, WithUser,
	// UserFromContext) is now tested in pkg/tenant. The db package
	// delegates all tenant context operations to pkg/tenant.

	// =================================================================
	// LEVEL 2: INTERFACE COMPLIANCE SPECIFICATIONS
	// These specs verify that db types satisfy CrossCodex interface contracts.
	// The db package now delegates tenant context to pkg/tenant.
	// The tenant_pool enforces isolation via ErrTenantRequired on
	// non-transactional operations, which is covered in Level 1 and
	// Level 3 specs.
	// =================================================================

	Describe("Interface Compliance", func() {
		Context("TenantConnection contract", func() {
			It("satisfies the Connection interface through NewTenantPool", func() {
				// NewTenantPool returns TenantConnection which embeds Connection.
				// Verify the returned value implements Connection at compile time.
				conn := db.NewTenantPool(nil)
				Expect(conn).NotTo(BeNil())

				// Also verify it is usable as a Connection
				var _ db.Connection = conn
			})
		})
	})

	Describe("Telemetry Integration", func() {
		Context("when creating a pool without telemetry", func() {
			It("has nil telemetry fields", func() {
				conn := db.ExportNewClosedPool()
				// ExportNewClosedPool returns Connection; the underlying
				// *pgPool also satisfies Pool, which ExportTelemetryFields expects.
				pool, ok := conn.(db.Pool)
				Expect(ok).To(BeTrue(), "closed pool should satisfy Pool interface")
				tf := db.ExportTelemetryFields(pool)
				Expect(tf.HasTracer).To(BeFalse(), "tracer should be nil without telemetry")
				Expect(tf.HasMeter).To(BeFalse(), "meter should be nil without telemetry")
				Expect(tf.HasQueryCounter).To(BeFalse(), "queryCounter should be nil without telemetry")
				Expect(tf.HasQueryLatency).To(BeFalse(), "queryLatency should be nil without telemetry")
				Expect(tf.HasTxCounter).To(BeFalse(), "txCounter should be nil without telemetry")
				Expect(tf.HasConnGauge).To(BeFalse(), "connGauge should be nil without telemetry")
			})
		})

		Context("when WithTelemetry option is provided", func() {
			It("creates a valid option function", func() {
				tp := tracenoop.NewTracerProvider()
				tracer := tp.Tracer("db-test")
				mp := metricnoop.NewMeterProvider()
				meter := mp.Meter("db-test")

				opt := db.WithTelemetry(tracer, meter)
				Expect(opt).NotTo(BeNil())
			})
		})
	})

	// =================================================================
	// LEVEL 3: TECHNICAL EDGE CASES
	// Comprehensive coverage of edge cases from pool_test.go and tenant_pool_test.go
	// =================================================================

	Describe("Pool Configuration Edge Cases", func() {
		Context("when constructing PoolConfig via NewPoolConfigFrom", func() {
			It("stores all provided parameters", func() {
				cfg := db.NewPoolConfigFrom(
					"postgres://localhost/db1",       // DevSkim: ignore DS162092 - test fixture
					"postgres://localhost/db1_graph", // DevSkim: ignore DS162092 - test fixture
					50, "verify-full", []string{"pgcrypto"},
				)

				Expect(cfg.DSN).To(Equal("postgres://localhost/db1"))            // DevSkim: ignore DS162092 - test fixture
				Expect(cfg.GraphDSN).To(Equal("postgres://localhost/db1_graph")) // DevSkim: ignore DS162092 - test fixture
				Expect(cfg.MaxOpenConns).To(Equal(50))
				Expect(cfg.SSLMode).To(Equal("verify-full"))
				Expect(cfg.Extensions).To(Equal([]string{"pgcrypto"}))
			})

			It("handles zero extensions gracefully", func() {
				cfg := db.NewPoolConfigFrom(
					"postgres://localhost/db2",       // DevSkim: ignore DS162092 - test fixture
					"postgres://localhost/db2_graph", // DevSkim: ignore DS162092 - test fixture
					5, "disable", nil,
				)
				Expect(cfg.Extensions).To(BeNil())
			})

			It("handles empty extensions slice", func() {
				cfg := db.NewPoolConfigFrom(
					"postgres://localhost/db3",       // DevSkim: ignore DS162092 - test fixture
					"postgres://localhost/db3_graph", // DevSkim: ignore DS162092 - test fixture
					5, "disable", []string{},
				)
				Expect(cfg.Extensions).To(BeEmpty())
			})
		})

		Context("when creating a pool with invalid configuration", func() {
			It("returns an error for a non-URI DSN", func() {
				_, err := db.NewPool(db.PoolConfig{DSN: "not-a-valid-dsn"})
				Expect(err).To(HaveOccurred())
			})

			It("returns an error for an empty DSN", func() {
				_, err := db.NewPool(db.PoolConfig{DSN: ""})
				Expect(err).To(HaveOccurred())
			})

			It("redacts URI-style passwords in error output", func() {
				password := "hunter2"
				dsn := "postgres://user:" + password + "@unreachable:5432/db?sslmode=disable" // DevSkim: ignore DS162092 - test fixture
				_, err := db.NewPool(db.PoolConfig{DSN: dsn})
				Expect(err).To(HaveOccurred())

				errMsg := err.Error()
				Expect(errMsg).NotTo(ContainSubstring(password))
				Expect(errMsg).To(ContainSubstring("REDACTED"))
			})

			It("does not leak passwords from keyword=value DSNs in errors", func() {
				// Keyword=value DSNs go through redactDSN internally.
				// Since NewPool parses via pgx which expects URI format,
				// a kv-style DSN will fail parsing, but the error path
				// should still redact. We verify the exported behavior.
				dsn := "host=unreachable port=5432 user=admin password=topsecret dbname=mydb sslmode=disable"
				_, err := db.NewPool(db.PoolConfig{DSN: dsn})
				Expect(err).To(HaveOccurred())

				errMsg := err.Error()
				Expect(errMsg).NotTo(ContainSubstring("topsecret"))
			})
		})

		Context("when applying functional options", func() {
			It("accepts WithMaxIdleConns option", func() {
				opt := db.WithMaxIdleConns(20)
				Expect(opt).NotTo(BeNil())
			})

			It("accepts WithConnMaxLifetime option", func() {
				opt := db.WithConnMaxLifetime(10 * time.Minute)
				Expect(opt).NotTo(BeNil())
			})
		})
	})

	// Tenant context edge cases (extracting tenant/user from context,
	// stacking values, overwriting) are now tested in pkg/tenant.

	Describe("TenantPool Operation Rejection Edge Cases", func() {
		var tp db.TenantConnection

		BeforeEach(func() {
			// nil underlying pool is fine because Query/Exec/QueryRow
			// reject before touching it, and Begin checks tenant first.
			tp = db.NewTenantPool(nil)
		})

		Context("when calling Query on TenantPool", func() {
			It("returns ErrTenantRequired", func() {
				_, err := tp.Query(context.Background(), "SELECT 1")
				Expect(err).To(MatchError(db.ErrTenantRequired))
			})
		})

		Context("when calling Exec on TenantPool", func() {
			It("returns ErrTenantRequired", func() {
				err := tp.Exec(context.Background(), "SELECT 1")
				Expect(err).To(MatchError(db.ErrTenantRequired))
			})
		})

		Context("when calling QueryRow on TenantPool", func() {
			It("returns ErrTenantRequired on Scan", func() {
				row := tp.QueryRow(context.Background(), "SELECT 1")
				err := row.Scan()
				Expect(err).To(MatchError(db.ErrTenantRequired))
			})

			It("returns ErrTenantRequired regardless of Scan arguments", func() {
				row := tp.QueryRow(context.Background(), "SELECT 1")
				var a, b string
				err := row.Scan(&a, &b)
				Expect(err).To(MatchError(db.ErrTenantRequired))
			})
		})

		Context("when calling Begin on TenantPool without tenant", func() {
			It("returns ErrTenantRequired", func() {
				_, err := tp.Begin(context.Background())
				Expect(err).To(MatchError(db.ErrTenantRequired))
			})
		})
	})

	Describe("Credential Redaction Edge Cases", func() {
		// These specs exercise redactDSN indirectly through NewPool error paths.
		// Direct redactDSN coverage is in the "Internal redactDSN Function" section.

		DescribeTable("password is never present in NewPool error messages",
			func(dsn string, password string) {
				_, err := db.NewPool(db.PoolConfig{DSN: dsn})
				Expect(err).To(HaveOccurred())

				errMsg := err.Error()
				if password != "" {
					Expect(errMsg).NotTo(ContainSubstring(password),
						"error message should not contain password %q", password)
				}
			},
			Entry("URI with password",
				"postgres://user:secret@unreachable:5432/db?sslmode=disable", // DevSkim: ignore DS162092 - test fixture
				"secret"),
			Entry("URI without password",
				"postgres://user@unreachable:5432/db", // DevSkim: ignore DS162092 - test fixture
				""),
			Entry("keyword=value with password",
				"host=unreachable port=5432 user=admin password=secret dbname=mydb sslmode=disable",
				"secret"),
			Entry("keyword=value with quoted password",
				"host=unreachable password='my secret' dbname=mydb",
				"my secret"),
			Entry("non-parseable DSN",
				"not-a-valid-dsn",
				""),
			Entry("empty DSN",
				"",
				""),
		)
	})

	Describe("Error Sentinel Values", func() {
		It("exposes distinct sentinel errors for different failure modes", func() {
			// Verify sentinel errors are distinct and non-nil
			sentinels := []error{
				db.ErrNoRows,
				db.ErrTxDone,
				db.ErrConnClosed,
				db.ErrTenantRequired,
				db.ErrExtensionMissing,
				db.ErrMigrationDirty,
				db.ErrPoolNotReady,
				db.ErrImmutableRecord,
				db.ErrTenantGraphViolation,
			}

			By("checking all sentinels are non-nil")
			for _, s := range sentinels {
				Expect(s).NotTo(BeNil())
			}

			By("checking all sentinels have distinct messages")
			seen := make(map[string]bool)
			for _, s := range sentinels {
				msg := s.Error()
				Expect(msg).NotTo(BeEmpty())
				Expect(seen[msg]).To(BeFalse(), "duplicate sentinel message: %s", msg)
				seen[msg] = true
			}
		})

		It("wraps ErrTenantRequired correctly through TenantPool", func() {
			tp := db.NewTenantPool(nil)
			_, err := tp.Query(context.Background(), "SELECT 1")
			Expect(errors.Is(err, db.ErrTenantRequired)).To(BeTrue())
		})
	})

	Describe("ExtensionError Behavior", func() {
		It("formats missing extensions in the error message", func() {
			extErr := &db.ExtensionError{Missing: []string{"age", "vector"}}
			msg := extErr.Error()
			Expect(msg).To(ContainSubstring("age"))
			Expect(msg).To(ContainSubstring("vector"))
		})

		It("unwraps to ErrExtensionMissing sentinel", func() {
			extErr := &db.ExtensionError{Missing: []string{"pgcrypto"}}
			Expect(errors.Is(extErr, db.ErrExtensionMissing)).To(BeTrue())
		})
	})

	Describe("PoolConfig Struct Edge Cases", func() {
		It("supports all configuration fields including optional ones", func() {
			cfg := db.PoolConfig{
				DSN:          "postgres://localhost/db",  // DevSkim: ignore DS162092 - test fixture
				GraphDSN:     "postgres://localhost/dbg", // DevSkim: ignore DS162092 - test fixture
				MaxOpenConns: 25,
				MaxIdleConns: 10,
				ConnMaxLife:  15 * time.Minute,
				SSLMode:      "verify-ca",
				Extensions:   []string{"age", "vector", "pgcrypto"},
			}

			Expect(cfg.DSN).NotTo(BeEmpty())
			Expect(cfg.GraphDSN).NotTo(BeEmpty())
			Expect(cfg.MaxOpenConns).To(Equal(25))
			Expect(cfg.MaxIdleConns).To(Equal(10))
			Expect(cfg.ConnMaxLife).To(Equal(15 * time.Minute))
			Expect(cfg.SSLMode).To(Equal("verify-ca"))
			Expect(cfg.Extensions).To(HaveLen(3))
		})

		It("has zero values for unset fields", func() {
			cfg := db.PoolConfig{}
			Expect(cfg.DSN).To(BeEmpty())
			Expect(cfg.MaxOpenConns).To(BeZero())
			Expect(cfg.Extensions).To(BeNil())
		})
	})

	Describe("Security: DSN Password Redaction via NewPool", func() {
		It("redacts passwords in URI-style DSNs", func() {
			dsn := "postgres://user:supersecret@unreachable:5432/db?sslmode=disable" // DevSkim: ignore DS162092 - test fixture
			_, err := db.NewPool(db.PoolConfig{DSN: dsn})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).NotTo(ContainSubstring("supersecret"))
			Expect(err.Error()).To(ContainSubstring("REDACTED"))
		})

		It("leaves URI-style DSNs without passwords unmodified in errors", func() {
			dsn := "postgres://user@unreachable:5432/db" // DevSkim: ignore DS162092 - test fixture
			_, err := db.NewPool(db.PoolConfig{DSN: dsn})
			Expect(err).To(HaveOccurred())
			// No REDACTED because there's no password to redact
			Expect(err.Error()).To(ContainSubstring("user"))
		})

		It("redacts passwords in keyword=value DSNs", func() {
			dsn := "host=unreachable port=5432 user=admin password=secret dbname=mydb sslmode=disable"
			_, err := db.NewPool(db.PoolConfig{DSN: dsn})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).NotTo(ContainSubstring("secret"))
		})

		It("redacts quoted passwords in keyword=value DSNs", func() {
			dsn := "host=unreachable password='my secret' dbname=mydb"
			_, err := db.NewPool(db.PoolConfig{DSN: dsn})
			Expect(err).To(HaveOccurred())

			errMsg := err.Error()
			Expect(errMsg).NotTo(ContainSubstring("my secret"))
		})

		It("handles unparseable DSNs without leaking content", func() {
			dsn := "not-a-valid-dsn"
			_, err := db.NewPool(db.PoolConfig{DSN: dsn})
			Expect(err).To(HaveOccurred())
			// The error should reference the unparseable marker or generic message
			_ = err.Error() // should not panic
		})
	})

	// =================================================================
	// LEVEL 4: INTERNAL FUNCTION SPECIFICATIONS
	// These specs exercise unexported functions through export_test.go
	// to ensure complete coverage of internal logic.
	// =================================================================

	Describe("Internal Pool Options", func() {
		Context("when using default options", func() {
			It("sets maxIdleConns to 5", func() {
				opts := db.ExportDefaultOptions()
				Expect(opts.MaxIdleConns).To(Equal(5))
			})

			It("sets connMaxLife to 30 minutes", func() {
				opts := db.ExportDefaultOptions()
				Expect(opts.ConnMaxLife).To(Equal(30 * time.Minute))
			})
		})

		Context("when applying WithMaxIdleConns", func() {
			It("overrides the default maxIdleConns value", func() {
				opts := db.ExportApplyOption(db.WithMaxIdleConns(10))
				Expect(opts.MaxIdleConns).To(Equal(10))
			})

			It("does not change connMaxLife", func() {
				opts := db.ExportApplyOption(db.WithMaxIdleConns(10))
				Expect(opts.ConnMaxLife).To(Equal(30 * time.Minute))
			})
		})

		Context("when applying WithConnMaxLifetime", func() {
			It("overrides the default connMaxLife value", func() {
				opts := db.ExportApplyOption(db.WithConnMaxLifetime(5 * time.Minute))
				Expect(opts.ConnMaxLife).To(Equal(5 * time.Minute))
			})

			It("does not change maxIdleConns", func() {
				opts := db.ExportApplyOption(db.WithConnMaxLifetime(5 * time.Minute))
				Expect(opts.MaxIdleConns).To(Equal(5))
			})
		})
	})

	Describe("Internal redactDSN Function", func() {
		DescribeTable("redacts passwords correctly across DSN formats",
			func(dsn string, expected string, notContain string) {
				got := db.ExportRedactDSN(dsn)
				Expect(got).To(Equal(expected))
				if notContain != "" {
					Expect(got).NotTo(ContainSubstring(notContain))
				}
			},
			Entry("URI with password",
				"postgres://user:secret@localhost:5432/db?sslmode=disable",
				"postgres://user:REDACTED@localhost:5432/db?sslmode=disable",
				"secret"),
			Entry("URI without password",
				"postgres://user@localhost:5432/db", // DevSkim: ignore DS162092 - test fixture
				"postgres://user@localhost:5432/db",
				""),
			Entry("unparseable DSN",
				"not-a-valid-dsn",
				"<unparseable-dsn>",
				""),
			Entry("empty DSN",
				"",
				"<unparseable-dsn>",
				""),
			Entry("keyword=value with password",
				"host=localhost port=5432 user=admin password=secret dbname=mydb sslmode=disable",
				"host=localhost port=5432 user=admin password=REDACTED dbname=mydb sslmode=disable",
				"secret"),
			Entry("keyword=value without password",
				"host=localhost port=5432 user=admin dbname=mydb sslmode=disable",
				"host=localhost port=5432 user=admin dbname=mydb sslmode=disable",
				""),
			Entry("keyword=value with quoted password",
				"host=localhost password='my secret' dbname=mydb",
				"host=localhost password=REDACTED dbname=mydb",
				"my secret"),
			Entry("URI with a password query parameter",
				"postgres://user@localhost/db?sslmode=require&password=leaked",
				"postgres://user@localhost/db?password=REDACTED&sslmode=require",
				"leaked"),
			Entry("URI with passwords in both places, a key passphrase and odd case",
				"postgres://user:leaked1@localhost/db?PassWord=leaked2&password=leaked3&sslpassword=leaked4",
				"postgres://user:REDACTED@localhost/db?PassWord=REDACTED&password=REDACTED&sslpassword=REDACTED",
				"leaked"),
			Entry("URI whose query cannot be parsed",
				"postgres://user@localhost/db?password=leaked;x=%zz",
				"<unparseable-dsn>",
				"leaked"),
			Entry("keyword=value with an escaped quote in the password",
				`host=localhost password='my\'leaked part' dbname=mydb`,
				"host=localhost password=REDACTED dbname=mydb",
				"leaked"),
			Entry("keyword=value with an escaped space in the password",
				`host=localhost password=my\ leaked dbname=mydb`,
				"host=localhost password=REDACTED dbname=mydb",
				"leaked"),
			Entry("keyword=value with a key passphrase",
				"host=localhost sslpassword=leaked dbname=mydb",
				"host=localhost sslpassword=REDACTED dbname=mydb",
				"leaked"),
		)
	})

	Describe("Pool Close Idempotency", func() {
		It("returns nil when closing an already-closed pool", func() {
			pool := db.ExportNewClosedPool()
			err := pool.Close()
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("errRow Internal Behavior", func() {
		It("returns the stored error from Scan regardless of arguments", func() {
			row := db.ExportNewErrRow(db.ErrTenantRequired)
			err := row.Scan("a", "b")
			Expect(errors.Is(err, db.ErrTenantRequired)).To(BeTrue())
		})

		It("returns the stored error from Scan with no arguments", func() {
			row := db.ExportNewErrRow(db.ErrTenantRequired)
			err := row.Scan()
			Expect(errors.Is(err, db.ErrTenantRequired)).To(BeTrue())
		})
	})

	Describe("IsPgErrorCode", func() {
		It("returns true when the error carries the given SQLSTATE", func() {
			pgErr := &pgconn.PgError{Code: "23001"}
			Expect(db.IsPgErrorCode(pgErr, "23001")).To(BeTrue())
		})

		It("returns false for a different SQLSTATE", func() {
			pgErr := &pgconn.PgError{Code: "23505"}
			Expect(db.IsPgErrorCode(pgErr, "23001")).To(BeFalse())
		})

		It("returns true when the PgError is wrapped", func() {
			pgErr := &pgconn.PgError{Code: "42501"}
			wrapped := fmt.Errorf("outer: %w", pgErr)
			Expect(db.IsPgErrorCode(wrapped, "42501")).To(BeTrue())
		})

		It("returns false for a nil error", func() {
			Expect(db.IsPgErrorCode(nil, "23001")).To(BeFalse())
		})

		It("returns false for a non-PgError", func() {
			Expect(db.IsPgErrorCode(errors.New("plain"), "23001")).To(BeFalse())
		})
	})

	Describe("ClassifyPgError", func() {
		It("classifies 23001 as ErrImmutableRecord", func() {
			pgErr := &pgconn.PgError{Code: "23001", Message: "immutable"}
			classified := db.ClassifyPgError(pgErr)
			Expect(errors.Is(classified, db.ErrImmutableRecord)).To(BeTrue())
		})

		It("classifies 42501 as ErrTenantGraphViolation", func() {
			pgErr := &pgconn.PgError{Code: "42501", Message: "graph mismatch"}
			classified := db.ClassifyPgError(pgErr)
			Expect(errors.Is(classified, db.ErrTenantGraphViolation)).To(BeTrue())
		})

		It("returns the original error for unrecognized codes", func() {
			pgErr := &pgconn.PgError{Code: "23505", Message: "unique"}
			classified := db.ClassifyPgError(pgErr)
			Expect(classified).To(Equal(pgErr))
		})

		It("returns the original error for non-PgError", func() {
			plain := errors.New("plain error")
			classified := db.ClassifyPgError(plain)
			Expect(classified).To(Equal(plain))
		})
	})

})
