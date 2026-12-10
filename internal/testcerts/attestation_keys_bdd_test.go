package testcerts_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/internal/testcerts"
	"github.com/complytime-labs/crosscodex/pkg/attestation"
)

var _ = Describe("Attestation key pair", func() {
	var dir string

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
	})

	It("writes a pair attestation.LoadFileKeys accepts, with an owner-only private key", func() {
		Expect(testcerts.WriteAttestationKeypair(dir)).To(Succeed())

		_, err := attestation.LoadFileKeys(
			filepath.Join(dir, testcerts.AttestationKeyFile),
			filepath.Join(dir, testcerts.AttestationPubFile), false)
		Expect(err).NotTo(HaveOccurred())

		info, err := os.Stat(filepath.Join(dir, testcerts.AttestationKeyFile))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		Expect(testcerts.VerifyAttestationKeypair(dir)).To(Succeed())
	})

	It("fails to write into a directory that does not exist", func() {
		err := testcerts.WriteAttestationKeypair(filepath.Join(dir, "missing"))

		Expect(err).To(MatchError(ContainSubstring("write attestation private key")))
	})

	DescribeTable("verification rejects a broken set with an error naming the file",
		func(break_ func(dir string), want string) {
			Expect(testcerts.WriteAttestationKeypair(dir)).To(Succeed())
			break_(dir)

			Expect(testcerts.VerifyAttestationKeypair(dir)).To(MatchError(ContainSubstring(want)))
		},
		Entry("a missing public key", func(d string) {
			Expect(os.Remove(filepath.Join(d, testcerts.AttestationPubFile))).To(Succeed())
		}, testcerts.AttestationPubFile),
		Entry("a missing private key", func(d string) {
			Expect(os.Remove(filepath.Join(d, testcerts.AttestationKeyFile))).To(Succeed())
		}, testcerts.AttestationKeyFile),
		Entry("a private key that is not PEM", func(d string) {
			Expect(os.WriteFile(filepath.Join(d, testcerts.AttestationKeyFile), []byte("junk"), 0o600)).To(Succeed())
		}, "not valid PEM"),
		Entry("a public key from another pair", func(d string) {
			other := GinkgoT().TempDir()
			Expect(testcerts.WriteAttestationKeypair(other)).To(Succeed())
			pub, err := os.ReadFile(filepath.Join(other, testcerts.AttestationPubFile))
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(d, testcerts.AttestationPubFile), pub, 0o644)).To(Succeed())
		}, "does not match"),
	)

	Describe("KeepOrWriteAttestationKeypair", func() {
		var live, staging string

		BeforeEach(func() {
			live = filepath.Join(dir, "live")
			staging = filepath.Join(dir, "staging")
			Expect(os.Mkdir(live, 0o700)).To(Succeed())
			Expect(os.Mkdir(staging, 0o700)).To(Succeed())
		})

		It("copies a valid pair from the live set byte for byte, keeping the private key owner-only", func() {
			Expect(testcerts.WriteAttestationKeypair(live)).To(Succeed())

			Expect(testcerts.KeepOrWriteAttestationKeypair(live)(staging)).To(Succeed())

			for _, name := range []string{testcerts.AttestationKeyFile, testcerts.AttestationPubFile} {
				want, err := os.ReadFile(filepath.Join(live, name))
				Expect(err).NotTo(HaveOccurred())
				Expect(os.ReadFile(filepath.Join(staging, name))).To(Equal(want))
			}
			info, err := os.Stat(filepath.Join(staging, testcerts.AttestationKeyFile))
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		})

		DescribeTable("writes a new valid pair when the live one cannot be kept",
			func(prepare func(live string)) {
				prepare(live)

				Expect(testcerts.KeepOrWriteAttestationKeypair(live)(staging)).To(Succeed())

				Expect(testcerts.VerifyAttestationKeypair(staging)).To(Succeed())
			},
			Entry("no pair", func(string) {}),
			Entry("a corrupt private key", func(l string) {
				Expect(testcerts.WriteAttestationKeypair(l)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(l, testcerts.AttestationKeyFile), []byte("junk"), 0o600)).To(Succeed())
			}),
		)
	})
})
