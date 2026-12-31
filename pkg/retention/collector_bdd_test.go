package retention_test

import (
	"context"
	"errors"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/db/dbtest"
	"github.com/complytime-labs/crosscodex/pkg/retention"
	"github.com/complytime-labs/crosscodex/pkg/storage"
	"github.com/complytime-labs/crosscodex/pkg/storage/storagetest"
)

// collectorConn returns a connection whose transactions answer every Query
// with a fresh iteration over rows. The collectors run inside a transaction
// (the conn is a TenantConnection in production, whose Query is rejected).
func collectorConn(rows [][]any) *dbtest.Conn {
	return catalogConn(rows, nil)
}

// catalogConn is collectorConn with separate rows for the catalog collector's
// second query, which reads job configs.
func catalogConn(rows, jobConfigs [][]any) *dbtest.Conn {
	return &dbtest.Conn{Tx: &dbtest.Tx{
		QueryFunc: func(_ context.Context, sql string, _ ...any) (db.Rows, error) {
			if strings.Contains(sql, "config FROM jobs") {
				return dbtest.Rows(nil, jobConfigs...), nil
			}
			return dbtest.Rows(nil, rows...), nil
		},
	}}
}

// listingProvider returns a storage fake whose List returns objects verbatim,
// so a spec controls LastModified, which the fake otherwise stamps itself.
func listingProvider(objects []storage.ObjectMetadata) *storagetest.Fake {
	return &storagetest.Fake{
		ListFunc: func(context.Context, string) ([]storage.ObjectMetadata, error) { return objects, nil },
	}
}

var _ = Describe("dbCollector", func() {
	It("emits candidates only for expired completed jobs", func() {
		now := time.Now()
		fake := collectorConn([][]any{
			{"job-old", "t1", now.Add(-8 * 365 * 24 * time.Hour)},
			{"job-new", "t1", now.Add(-1 * time.Hour)},
		})
		p, _ := retention.NewPolicy(config.RetentionConfig{Defaults: config.RetentionTiers{JobResults: "7y"}})
		got, err := retention.NewDBCollector(fake).Collect(context.Background(), p, now)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1))
		Expect(got[0].ID).To(Equal("job-old"))
	})

	It("stamps candidates with StorePostgres and ClassJobResults", func() {
		now := time.Now()
		fake := collectorConn([][]any{
			{"job-old", "tenant-a", now.Add(-8 * 365 * 24 * time.Hour)},
		})
		p, _ := retention.NewPolicy(config.RetentionConfig{Defaults: config.RetentionTiers{JobResults: "7y"}})
		got, err := retention.NewDBCollector(fake).Collect(context.Background(), p, now)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1))
		Expect(got[0].Store).To(Equal(retention.StorePostgres))
		Expect(got[0].Class).To(Equal(retention.ClassJobResults))
		Expect(got[0].TenantID).To(Equal("tenant-a"))
	})
})

var _ = Describe("catalogCollector", func() {
	It("emits only expired catalogs stamped with StorePostgres and ClassCatalogs", func() {
		now := time.Now()
		fake := collectorConn([][]any{
			{"cat-old", "t1", now.Add(-8 * 365 * 24 * time.Hour), false},
			{"cat-new", "t1", now.Add(-1 * time.Hour), false},
		})
		p, _ := retention.NewPolicy(config.RetentionConfig{Defaults: config.RetentionTiers{Catalogs: "7y"}})
		got, err := retention.NewCatalogCollector(fake).Collect(context.Background(), p, now)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1))
		Expect(got[0].ID).To(Equal("cat-old"))
		Expect(got[0].Store).To(Equal(retention.StorePostgres))
		Expect(got[0].Class).To(Equal(retention.ClassCatalogs))
		Expect(got[0].TenantID).To(Equal("t1"))
		Expect(got[0].Protected).To(BeFalse())
	})

	It("marks an expired document's current version protected and leaves superseded ones purgeable", func() {
		now := time.Now()
		old := now.Add(-8 * 365 * 24 * time.Hour)
		fake := collectorConn([][]any{
			{"cat-current", "t1", old, true},
			{"cat-superseded", "t1", old, false},
		})
		p, _ := retention.NewPolicy(config.RetentionConfig{Defaults: config.RetentionTiers{Catalogs: "7y"}})
		got, err := retention.NewCatalogCollector(fake).Collect(context.Background(), p, now)
		Expect(err).NotTo(HaveOccurred())
		protected := map[string]bool{}
		for _, c := range got {
			protected[c.ID] = c.Protected
		}
		Expect(protected).To(Equal(map[string]bool{"cat-current": true, "cat-superseded": false}))
	})
})

var _ = Describe("objectCollector", func() {
	It("emits candidates only for expired objects", func() {
		now := time.Now()
		oldTS := now.Add(-8 * 365 * 24 * time.Hour).Unix()
		newTS := now.Add(-1 * time.Hour).Unix()
		prov := listingProvider([]storage.ObjectMetadata{
			{Key: "attestation/old.json", Size: 512, LastModified: oldTS},
			{Key: "attestation/new.json", Size: 128, LastModified: newTS},
		})
		p, _ := retention.NewPolicy(config.RetentionConfig{Defaults: config.RetentionTiers{Attestation: "7y"}})
		got, err := retention.NewObjectCollector(prov, retention.ClassAttestation, "t1").Collect(context.Background(), p, now)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1))
		Expect(got[0].ID).To(Equal("attestation/old.json"))
	})

	It("stamps candidates with StoreObject and the configured class", func() {
		now := time.Now()
		oldTS := now.Add(-8 * 365 * 24 * time.Hour).Unix()
		prov := listingProvider([]storage.ObjectMetadata{
			{Key: "attestation/abc.json", Size: 256, LastModified: oldTS},
		})
		p, _ := retention.NewPolicy(config.RetentionConfig{Defaults: config.RetentionTiers{Attestation: "7y"}})
		got, err := retention.NewObjectCollector(prov, retention.ClassAttestation, "tenant-b").Collect(context.Background(), p, now)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1))
		Expect(got[0].Store).To(Equal(retention.StoreObject))
		Expect(got[0].Class).To(Equal(retention.ClassAttestation))
		Expect(got[0].TenantID).To(Equal("tenant-b"))
		Expect(got[0].ObjectKey).To(Equal("attestation/abc.json"))
		Expect(got[0].Size).To(Equal(int64(256)))
	})

	It("converts LastModified unix timestamp to UTC CreatedAt", func() {
		now := time.Now()
		ts := now.Add(-8 * 365 * 24 * time.Hour)
		prov := listingProvider([]storage.ObjectMetadata{
			{Key: "attestation/ts.json", Size: 64, LastModified: ts.Unix()},
		})
		p, _ := retention.NewPolicy(config.RetentionConfig{Defaults: config.RetentionTiers{Attestation: "7y"}})
		got, err := retention.NewObjectCollector(prov, retention.ClassAttestation, "t1").Collect(context.Background(), p, now)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1))
		Expect(got[0].CreatedAt).To(Equal(time.Unix(ts.Unix(), 0).UTC()))
	})
})

var _ = Describe("collectors with nothing expired", func() {
	now := time.Now()
	recent := now.Add(-1 * time.Hour)

	DescribeTable("return an empty slice",
		func(newCollector func() retention.Collector, tiers config.RetentionTiers) {
			p, _ := retention.NewPolicy(config.RetentionConfig{Defaults: tiers})
			got, err := newCollector().Collect(context.Background(), p, now)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(BeEmpty())
		},
		Entry("the DB collector when no jobs are expired",
			func() retention.Collector {
				return retention.NewDBCollector(collectorConn([][]any{{"job-new", "t1", recent}}))
			},
			config.RetentionTiers{JobResults: "7y"}),
		Entry("the DB collector when there are no rows",
			func() retention.Collector { return retention.NewDBCollector(collectorConn(nil)) },
			config.RetentionTiers{JobResults: "7y"}),
		Entry("the catalog collector when no catalogs are expired",
			func() retention.Collector {
				return retention.NewCatalogCollector(collectorConn([][]any{{"cat-new", "t1", recent, false}}))
			},
			config.RetentionTiers{Catalogs: "7y"}),
		Entry("the object collector when no objects are expired",
			func() retention.Collector {
				prov := listingProvider([]storage.ObjectMetadata{
					{Key: "attestation/new.json", Size: 128, LastModified: recent.Unix()},
				})
				return retention.NewObjectCollector(prov, retention.ClassAttestation, "t1")
			},
			config.RetentionTiers{Attestation: "7y"}),
	)
})

var _ = Describe("what a job hold needs to find a job's data", func() {
	var (
		now    = time.Now()
		old    = now.Add(-8 * 365 * 24 * time.Hour)
		policy retention.Policy
	)

	BeforeEach(func() {
		var err error
		policy, err = retention.NewPolicy(config.RetentionConfig{Defaults: config.RetentionTiers{Catalogs: "7y", Attestation: "7y"}})
		Expect(err).NotTo(HaveOccurred())
	})

	jobsOf := func(conn db.Connection) map[string][]string {
		got, err := retention.NewCatalogCollector(conn).Collect(context.Background(), policy, now)
		Expect(err).NotTo(HaveOccurred())
		jobs := map[string][]string{}
		for _, c := range got {
			jobs[c.ID] = c.JobIDs
		}
		return jobs
	}

	It("lists the jobs that use a catalog as source or target", func() {
		Expect(jobsOf(catalogConn(
			[][]any{{"cat-a", "t1", old, false}, {"cat-b", "t1", old, false}, {"cat-c", "t1", old, false}},
			[][]any{
				{"job-1", []byte(`{"catalog_id":"cat-a","target_catalog_id":"cat-b"}`)},
				{"job-2", []byte(`{"catalog_id":"cat-b","target_catalog_id":"cat-b"}`)},
			},
		))).To(Equal(map[string][]string{
			"cat-a": {"job-1"},
			"cat-b": {"job-1", "job-2"},
			"cat-c": nil,
		}))
	})

	// The job may use any catalog, so a hold on it must keep them all.
	It("counts a job whose config cannot be read as using every catalog", func() {
		Expect(jobsOf(catalogConn(
			[][]any{{"cat-a", "t1", old, false}, {"cat-b", "t1", old, false}},
			[][]any{{"job-broken", []byte(`not json`)}, {"job-null", nil}},
		))).To(Equal(map[string][]string{
			"cat-a": {"job-broken", "job-null"},
			"cat-b": {"job-broken", "job-null"},
		}))
	})

	It("fails when the job configs cannot be read", func() {
		conn := &dbtest.Conn{Tx: &dbtest.Tx{
			QueryFunc: func(_ context.Context, sql string, _ ...any) (db.Rows, error) {
				if strings.Contains(sql, "config FROM jobs") {
					return nil, errors.New("connection lost")
				}
				return dbtest.Rows(nil, []any{"cat-a", "t1", old, false}), nil
			},
		}}
		_, err := retention.NewCatalogCollector(conn).Collect(context.Background(), policy, now)
		Expect(err).To(MatchError(ContainSubstring("connection lost")))
	})

	DescribeTable("reads an attestation's job from its key",
		func(key string, wantJobs []string, wantUnknown bool) {
			prov := listingProvider([]storage.ObjectMetadata{{Key: key, LastModified: old.Unix()}})
			got, err := retention.NewObjectCollector(prov, retention.ClassAttestation, "t1").Collect(context.Background(), policy, now)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(HaveLen(1))
			Expect(got[0].JobIDs).To(Equal(wantJobs))
			Expect(got[0].UnknownJob).To(Equal(wantUnknown))
		},
		Entry("bundle", "attestation/job-1/bundle.json", []string{"job-1"}, false),
		Entry("nested link", "attestation/job-1/links/synthesis.json", []string{"job-1"}, false),
		Entry("import record, filed by document", "attestation/ingest/docs/abc", nil, true),
		Entry("key with no job segment", "attestation/abc123.json", nil, true),
		Entry("key with an empty job segment", "attestation//bundle.json", nil, true),
	)
})
