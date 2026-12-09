package promptsafe_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestPromptsafe(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Promptsafe Suite")
}
