package llmextract_test

import (
	"regexp"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestLLMExtract(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "LLMExtract Suite")
}

// idForm is the form of an id ParseExtraction keeps; the property and fuzz
// specs check it independently of the implementation's own pattern.
var idForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._()-]{0,63}$`)
