package config_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/config"
)

// database.ssl_mode reaches the driver only through the DSNs, so these specs
// check the DSNs a load returns.
var _ = Describe("database.ssl_mode", func() {
	const url = "postgres://app_user@db:5432/crosscodex"

	load := func(yaml string) (*config.Config, error) {
		home := GinkgoT().TempDir()
		GinkgoT().Setenv("XDG_CONFIG_HOME", home)
		dir := filepath.Join(home, "crosscodex")
		Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yaml), 0o600)).To(Succeed())
		return config.NewLoader().Load(context.Background())
	}
	dsnWith := func(mode, dsn string) (string, error) {
		cfg, err := load("database:\n  ssl_mode: " + mode + "\n  dsn: \"" + dsn + "\"\n")
		if err != nil {
			return "", err
		}
		return cfg.Database.DSN, nil
	}

	DescribeTable("is added to a DSN that names no sslmode",
		func(mode, dsn, want string) {
			Expect(dsnWith(mode, dsn)).To(Equal(want))
		},
		Entry("URL without a query", "verify-full", url, url+"?sslmode=verify-full"),
		Entry("URL with a query, kept as written", "require", url+"?sslrootcert=/a%20b/ca.pem", url+"?sslrootcert=/a%20b/ca.pem&sslmode=require"),
		Entry("URL ending in ?", "require", url+"?", url+"?sslmode=require"),
		Entry("keyword=value", "verify-ca", "host=db user=app_user", "host=db user=app_user sslmode=verify-ca"),
		Entry("keyword=value whose password contains the text sslmode=", "verify-full",
			"host=db password='x sslmode=disable' user=app_user", "host=db password='x sslmode=disable' user=app_user sslmode=verify-full"),
		Entry("disable", "disable", url, url+"?sslmode=disable"),
	)

	DescribeTable("leaves the DSN alone",
		func(mode, dsn string) {
			Expect(dsnWith(mode, dsn)).To(Equal(dsn))
		},
		// The driver's own default is prefer, and it reads PGSSLMODE first.
		Entry("under the default mode, so PGSSLMODE still applies", "prefer", url),
		Entry("when it asks for the same", "verify-full", url+"?sslmode=verify-full"),
		Entry("when it is stricter", "require", url+"?sslmode=verify-full"),
		Entry("when it is stricter, keyword=value", "require", "host=db sslmode = 'verify-full'"),
		Entry("when neither requires TLS", "prefer", url+"?sslmode=disable"),
		Entry("when it is empty", "verify-full", ""),
		Entry("when ssl=true already asks for require", "require", url+"?ssl=true"),
	)

	DescribeTable("refuses a DSN that asks for less",
		func(mode, dsn, dsnMode string) {
			_, err := dsnWith(mode, dsn)
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err).To(MatchError(ContainSubstring("database.dsn asks for sslmode " + `"` + dsnMode + `"`)))
			Expect(err).To(MatchError(ContainSubstring("remove sslmode from the DSN")))
			Expect(err.Error()).NotTo(ContainSubstring("hunter2"))
		},
		Entry("disable under verify-full", "verify-full", "postgres://app_user:hunter2@db/x?sslmode=disable", "disable"),
		Entry("require under verify-full", "verify-full", "postgres://app_user:hunter2@db/x?sslmode=require", "require"),
		Entry("prefer under require", "require", "postgres://app_user:hunter2@db/x?sslmode=prefer", "prefer"),
		Entry("the last of two in keyword=value, which the driver uses", "require", "host=db password=hunter2 sslmode=verify-full sslmode=disable", "disable"),
		Entry("the weaker of two in a URL", "require", "postgres://app_user:hunter2@db/x?sslmode=verify-full&sslmode=disable", "disable"),
		Entry("the ssl=true alias under verify-full", "verify-full", "postgres://app_user:hunter2@db/x?ssl=true", "require"),
	)

	It("refuses a DSN whose query it cannot read, without echoing it", func() {
		_, err := dsnWith("verify-full", "postgres://app_user@db/x?password=hunter2;sslmode=disable")
		Expect(err).To(MatchError(ContainSubstring("database.dsn")))
		Expect(err.Error()).NotTo(ContainSubstring("hunter2"))
	})

	It("reaches every database connection", func() {
		cfg, err := load(`
database:
  ssl_mode: verify-full
  dsn: postgres://app_user@db/x
  migration_dsn: postgres://owner@db/x
  graph_dsn: postgres://graph_user@db/x
  purge_dsn: postgres://purge_user@db/x
  tenant_admin_dsn: postgres://tenant_admin@db/x
backup:
  dsn: postgres://backup_user@db/x
`)
		Expect(err).NotTo(HaveOccurred())
		d := cfg.Database
		for _, dsn := range []string{d.DSN, d.MigrationDSN, d.GraphDSN, d.PurgeDSN, d.TenantAdminDSN, cfg.Backup.DSN} {
			Expect(dsn).To(HaveSuffix("?sslmode=verify-full"))
		}
	})

	It("refuses an unknown mode, listing the valid ones", func() {
		_, err := dsnWith("strict", url)
		Expect(err).To(MatchError(config.ErrInvalidConfig))
		Expect(err).To(MatchError(ContainSubstring(`database.ssl_mode "strict"`)))
		Expect(err).To(MatchError(ContainSubstring("disable, allow, prefer, require, verify-ca, verify-full")))
	})
})
