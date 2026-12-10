package callersafe_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestCallersafe(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Callersafe Suite")
}
