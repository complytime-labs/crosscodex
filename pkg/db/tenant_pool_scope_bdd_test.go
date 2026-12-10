//go:build !integration

package db_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/authn"
	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

var _ = Describe("tenant scope statement", func() {
	begin := func(newConn func(db.Pool) db.TenantConnection) []string {
		pool, execs := db.ExportNewRecordingPool()
		ctx, err := tenant.WithTenant(context.Background(), "acme")
		Expect(err).NotTo(HaveOccurred())
		_, err = newConn(pool).Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		return execs()
	}

	It("NewTenantPool enters the tenant through enter_tenant, which refuses deleted tenants", func() {
		Expect(begin(db.NewTenantPool)).To(Equal([]string{"SELECT public.enter_tenant($1)[acme]"}))
	})

	It("NewRetentionTenantPool sets the tenant directly so deleted tenants stay reachable", func() {
		Expect(begin(db.NewRetentionTenantPool)).To(Equal([]string{"SELECT set_config('app.current_tenant', $1, true)[acme]"}))
	})

	It("NewRetentionTenantPool still requires a tenant in the context", func() {
		_, err := db.NewRetentionTenantPool(nil).Begin(context.Background())
		Expect(err).To(MatchError(db.ErrTenantRequired))
	})
})

var _ = Describe("user scope statement", func() {
	const (
		enter   = "SELECT public.enter_tenant($1)[acme]"
		setUser = "SELECT set_config('app.current_user', $1, true)[alice]"
	)
	begin := func(user string, identity *authn.Identity) []string {
		pool, execs := db.ExportNewRecordingPool()
		ctx, err := tenant.WithTenant(context.Background(), "acme")
		Expect(err).NotTo(HaveOccurred())
		ctx = tenant.WithUser(ctx, user)
		if identity != nil {
			ctx = authn.WithIdentity(ctx, identity)
		}
		_, err = db.NewTenantPool(pool).Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		return execs()
	}
	identity := func(tenantID, subject string, roles ...string) *authn.Identity {
		return &authn.Identity{TenantID: tenantID, Subject: subject, Roles: roles}
	}

	DescribeTable("scopes the jobs a user sees to its own unless it is an admin of the tenant",
		func(user string, id *authn.Identity, want []string) {
			Expect(begin(user, id)).To(Equal(want))
		},
		Entry("a user without an identity is scoped to its own jobs", "alice", nil, []string{enter, setUser}),
		Entry("a reviewer is scoped to its own jobs", "alice", identity("acme", "alice", authn.RoleReviewer), []string{enter, setUser}),
		Entry("an admin of the tenant sees every job of the tenant", "alice", identity("acme", "alice", authn.RoleAdmin), []string{enter}),
		Entry("an admin and reviewer of the tenant sees every job of the tenant", "alice", identity("acme", "alice", authn.RoleReviewer, authn.RoleAdmin), []string{enter}),
		Entry("an admin of another tenant is scoped to its own jobs", "alice", identity("other", "alice", authn.RoleAdmin), []string{enter, setUser}),
		Entry("an admin identity of another subject than the user is scoped to the user's jobs", "alice", identity("acme", "mallory", authn.RoleAdmin), []string{enter, setUser}),
		Entry("a call without a user sets no user", "", identity("acme", "alice", authn.RoleAdmin), []string{enter}),
	)
})
