//go:build !integration

package db_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/db"
)

var _ = Describe("Schema version ahead of the binary", func() {
	It("embeds only the baseline while pre-release schema versions are refused", func() {
		latest, err := db.LatestMigrationVersion()
		Expect(err).NotTo(HaveOccurred())
		Expect(latest).To(Equal(uint(1)),
			"a migration after the baseline reuses a version an earlier pre-release build recorded: "+
				"remove the pre-release refusal (lastPreReleaseVersion in role_check.go) together with adding it")
	})

	DescribeTable("accepts a version the binary has",
		func(version int64) {
			Expect(db.ExportVersionAheadError(version, 1)).To(Succeed())
		},
		Entry("the latest version", int64(1)),
		Entry("an older version", int64(0)),
	)

	DescribeTable("tells the operator to recreate a database an earlier pre-release build migrated",
		func(version int64) {
			err := db.ExportVersionAheadError(version, 1)
			Expect(err).To(MatchError(db.ErrPreReleaseSchema))
			Expect(err).To(MatchError(And(
				ContainSubstring("the database was migrated by an earlier pre-release build of crosscodexd: its schema is at version"),
				ContainSubstring("folded into the baseline (version 1)"),
				ContainSubstring("cannot be upgraded"),
				ContainSubstring("task deploy:down VOLUMES=1"),
				ContainSubstring("then run `crosscodexd migrate`"))))
		},
		Entry("version 2", int64(2)),
		Entry("version 4", int64(4)),
		Entry("the highest version a pre-release build recorded", db.ExportLastPreReleaseVersion),
	)

	It("tells the operator to upgrade when the schema is newer than any pre-release build", func() {
		err := db.ExportVersionAheadError(db.ExportLastPreReleaseVersion+1, 1)
		Expect(err).NotTo(MatchError(db.ErrPreReleaseSchema))
		Expect(err).To(MatchError(And(
			ContainSubstring("newer than this crosscodexd (version 1)"),
			ContainSubstring("Upgrade crosscodexd"))))
	})
})
