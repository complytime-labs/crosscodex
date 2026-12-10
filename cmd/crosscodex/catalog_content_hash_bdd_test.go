package main

import (
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/internal/catalog"
	"github.com/complytime-labs/crosscodex/pkg/storage"
)

const asvsFixture = "../../internal/catalog/testdata/ingestion/owasp-asvs-5.0.0-excerpt.json"

var _ = Describe("catalog content-hash", func() {
	writeTemp := func(content []byte) string {
		path := filepath.Join(GinkgoT().TempDir(), "catalog.json")
		Expect(os.WriteFile(path, content, 0o600)).To(Succeed())
		return path
	}

	// The v1 hash literal is pinned once, in the adapter's specs.
	asvsHash := func() string {
		GinkgoHelper()
		data, err := os.ReadFile(asvsFixture)
		Expect(err).NotTo(HaveOccurred())
		meta, err := catalog.AdaptIngestionOutput(data)
		Expect(err).NotTo(HaveOccurred())
		return meta.ContentHash
	}

	It("prints the ingestion content hash in text", func() {
		stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", asvsFixture)
		Expect(err).NotTo(HaveOccurred())
		Expect(stdout).To(ContainSubstring("content_hash: " + asvsHash() + " (ingestion)"))
	})

	It("prints the path, kind and hash as JSON for ingestion output", func() {
		stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", "--json", asvsFixture)
		Expect(err).NotTo(HaveOccurred())
		var got map[string]string
		Expect(json.Unmarshal([]byte(stdout), &got)).To(Succeed())
		Expect(got).To(Equal(map[string]string{
			"path": asvsFixture, "kind": "ingestion", "content_hash": asvsHash(),
		}))
	})

	It("prints the content hash a role-less 1.2 output was imported under", func() {
		const path = "../../internal/catalog/testdata/ingestion/nist-sp800-171r3-excerpt.json"
		stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", "--json", path)
		Expect(err).NotTo(HaveOccurred())
		var got map[string]string
		Expect(json.Unmarshal([]byte(stdout), &got)).To(Succeed())
		// Pinned in internal/catalog's "pins the v1 hash of each fixture".
		Expect(got).To(Equal(map[string]string{
			"path": path, "kind": "ingestion", "content_hash": "4972a9e2932b12f9a072daed8cb733ad51f0cc70da2194bd8e242cdd73cff3cf",
		}))
	})

	It("hashes the bytes of an OSCAL catalog", func() {
		content := []byte(`{"catalog":{"uuid":"u","metadata":{"title":"t"}}}`)
		path := writeTemp(content)
		stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", "--json", path)
		Expect(err).NotTo(HaveOccurred())
		var got map[string]string
		Expect(json.Unmarshal([]byte(stdout), &got)).To(Succeed())
		Expect(got).To(Equal(map[string]string{
			"path": path, "kind": "bytes", "content_hash": storage.ContentHash(content),
		}))
	})

	It("prints no note for an OSCAL catalog, whose byte hash is the catalog's content_hash", func() {
		stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", writeTemp([]byte(`{"catalog":{"uuid":"u","metadata":{"title":"t"}}}`)))
		Expect(err).NotTo(HaveOccurred())
		Expect(stdout).To(ContainSubstring("(bytes)"))
		Expect(stdout).NotTo(ContainSubstring("Note:"))
	})

	DescribeTable("warns that the byte hash of a converted-document source is not the imported catalog's",
		func(content string) {
			stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", writeTemp([]byte(content)))
			Expect(err).NotTo(HaveOccurred())
			Expect(stdout).To(ContainSubstring("(bytes)"))
			Expect(stdout).To(ContainSubstring("Note:"))
			Expect(stdout).To(ContainSubstring("not the content hash 'catalog inspect' shows"))
			Expect(stdout).To(ContainSubstring("converted output (structured.json)"))
		},
		Entry("a PDF", "%PDF-1.7\n1 0 obj\n"),
		Entry("plain text", "1. Use MFA\n2. Patch weekly\n"),
		Entry("JSON that is not OSCAL", `{"elements":[]}`),
	)

	It("keeps the JSON for a source file free of the note", func() {
		stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", "--json", writeTemp([]byte("plain text")))
		Expect(err).NotTo(HaveOccurred())
		var got map[string]string
		Expect(json.Unmarshal([]byte(stdout), &got)).To(Succeed())
		Expect(got).To(HaveLen(3))
	})

	It("hashes the bytes when an OSCAL catalog also looks like ingestion output", func() {
		content := []byte(`{"catalog":{"uuid":"u","metadata":{"title":"t"}},"schema_version":"1","elements":[]}`)
		path := writeTemp(content)
		stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", "--json", path)
		Expect(err).NotTo(HaveOccurred())
		var got map[string]string
		Expect(json.Unmarshal([]byte(stdout), &got)).To(Succeed())
		Expect(got).To(Equal(map[string]string{
			"path": path, "kind": "bytes", "content_hash": storage.ContentHash(content),
		}))
	})

	DescribeTable("hashes the bytes of a file that is not ingestion output",
		func(content string) {
			path := writeTemp([]byte(content))
			stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", "--json", path)
			Expect(err).NotTo(HaveOccurred())
			var got map[string]string
			Expect(json.Unmarshal([]byte(stdout), &got)).To(Succeed())
			Expect(got).To(Equal(map[string]string{
				"path": path, "kind": "bytes", "content_hash": storage.ContentHash([]byte(content)),
			}))
		},
		Entry("plain text", "not json at all"),
		Entry("JSON without elements", `{"schema_version":"1.3"}`),
	)

	It("rejects ingestion output with a malformed mapping sha256 and prints nothing", func() {
		raw, err := os.ReadFile(asvsFixture)
		Expect(err).NotTo(HaveOccurred())
		var doc map[string]any
		Expect(json.Unmarshal(raw, &doc)).To(Succeed())
		source := doc["metadata"].(map[string]any)["source"].(map[string]any)
		source["mapping"] = map[string]any{"id": "m", "sha256": "not-a-hash", "mapping_version": 1}
		bad, err := json.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())

		stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", writeTemp(bad))
		Expect(err).To(MatchError(catalog.ErrInvalidIngestionOutput))
		Expect(stdout).To(BeEmpty())
	})

	It("prints the hash of ingestion output whose conversion report an import refuses", func() {
		raw, err := os.ReadFile(asvsFixture)
		Expect(err).NotTo(HaveOccurred())
		var doc map[string]any
		Expect(json.Unmarshal(raw, &doc)).To(Succeed())
		doc["metadata"].(map[string]any)["dropped"] = "none"
		bad, err := json.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())

		stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", "--json", writeTemp(bad))

		Expect(err).NotTo(HaveOccurred())
		var got map[string]string
		Expect(json.Unmarshal([]byte(stdout), &got)).To(Succeed())
		Expect(got["kind"]).To(Equal("ingestion"))
		Expect(got["content_hash"]).To(Equal(asvsHash()))
	})

	It("names the path of a missing file", func() {
		missing := filepath.Join(GinkgoT().TempDir(), "absent.json")
		_, _, err := execute(newRootCmd(), "catalog", "content-hash", missing)
		Expect(err).To(MatchError(ContainSubstring(missing)))
	})

	DescribeTable("rejects a wrong argument count with usage guidance",
		func(args ...string) {
			_, _, err := execute(newRootCmd(), append([]string{"catalog", "content-hash"}, args...)...)
			Expect(err).To(MatchError(ContainSubstring("requires a file path")))
			Expect(err).To(MatchError(ContainSubstring("crosscodex catalog content-hash <file>")))
		},
		Entry("with no arguments"),
		Entry("with two arguments", "a.json", "b.json"),
	)

	It("explains where the hash shows up and when ingestion applies", func() {
		stdout, _, err := execute(newRootCmd(), "catalog", "content-hash", "--help")
		Expect(err).NotTo(HaveOccurred())
		Expect(stdout).To(ContainSubstring("catalog inspect"))
	})
})
