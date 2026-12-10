package retention_test

import (
	"context"
	"database/sql"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/db/dbtest"
	"github.com/complytime-labs/crosscodex/pkg/retention"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// sqlStateError carries a SQLSTATE the way a driver error does.
type sqlStateError struct{ code string }

func (e sqlStateError) Error() string    { return "ERROR: scripted (SQLSTATE " + e.code + ")" }
func (e sqlStateError) SQLState() string { return e.code }

var _ = Describe("pgHoldStore error classification", func() {
	// scripted returns a store whose only transaction answers QueryRow with row.
	scripted := func(row db.Row) (retention.HoldStore, *dbtest.Tx) {
		tx := &dbtest.Tx{QueryRowFunc: func(context.Context, string, ...any) db.Row { return row }}
		return retention.NewPgHoldStore(&dbtest.Conn{Tx: tx}), tx
	}

	DescribeTable("Create",
		func(scanErr error, matcher func() OmegaMatcher) {
			store, tx := scripted(dbtest.Row(scanErr))
			_, err := store.Create(context.Background(), retention.Hold{Name: "burn-hold"})
			Expect(err).To(HaveOccurred())
			Expect(err).To(matcher())
			Expect(tx.Commits()).To(BeZero(), "a refused create commits nothing")
		},
		Entry("a unique violation is ErrHoldNameInUse", sqlStateError{"23505"},
			func() OmegaMatcher { return MatchError(retention.ErrHoldNameInUse) }),
		Entry("another SQLSTATE is not", sqlStateError{"23503"},
			func() OmegaMatcher { return Not(MatchError(retention.ErrHoldNameInUse)) }),
		Entry("a non-database error is not", errors.New("connection reset"),
			func() OmegaMatcher { return Not(MatchError(retention.ErrHoldNameInUse)) }),
	)

	It("does not wrap the driver's text in the sentinel for a duplicate name", func() {
		store, _ := scripted(dbtest.Row(sqlStateError{"23505"}))
		_, err := store.Create(context.Background(), retention.Hold{Name: "burn-hold"})
		Expect(err.Error()).NotTo(ContainSubstring("SQLSTATE"))
	})

	acme := func() context.Context {
		ctx, err := tenant.WithTenant(context.Background(), "acme")
		Expect(err).NotTo(HaveOccurred())
		return ctx
	}

	It("Release reports ErrHoldNotFound when no row was updated, and commits nothing", func() {
		store, tx := scripted(dbtest.Row(sql.ErrNoRows))
		Expect(store.Release(acme(), "burn-hold", "me")).To(MatchError(retention.ErrHoldNotFound))
		Expect(tx.Commits()).To(BeZero())
	})

	It("Release commits when a row was updated", func() {
		store, tx := scripted(dbtest.Row(nil, "hold-1"))
		Expect(store.Release(acme(), "burn-hold", "me")).To(Succeed())
		Expect(tx.Commits()).To(Equal(1))
	})

	It("Release leaves a driver error unclassified", func() {
		store, _ := scripted(dbtest.Row(errors.New("connection reset")))
		err := store.Release(acme(), "burn-hold", "me")
		Expect(err).To(HaveOccurred())
		Expect(err).NotTo(MatchError(retention.ErrHoldNotFound))
	})

	It("Release updates only the context tenant's hold, so a global or foreign hold of the name is never touched", func() {
		var query string
		var args []any
		tx := &dbtest.Tx{QueryRowFunc: func(_ context.Context, q string, a ...any) db.Row {
			query, args = q, a
			return dbtest.Row(nil, "hold-1")
		}}
		Expect(retention.NewPgHoldStore(&dbtest.Conn{Tx: tx}).Release(acme(), "burn-hold", "me")).To(Succeed())
		Expect(query).To(ContainSubstring("tenant_id = $3"))
		Expect(args).To(Equal([]any{"burn-hold", "me", "acme"}))
	})

	It("Release refuses a context without a tenant and opens no transaction", func() {
		conn := &dbtest.Conn{Tx: &dbtest.Tx{}}
		Expect(retention.NewPgHoldStore(conn).Release(context.Background(), "burn-hold", "me")).To(MatchError(db.ErrTenantRequired))
		Expect(conn.Begins()).To(BeZero())
	})
})
