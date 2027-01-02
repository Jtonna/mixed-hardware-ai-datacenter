package llama_test

import (
	"os"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/libtest"
)

func TestMain(m *testing.M) {
	os.Exit(libtest.SaveAnswers("library", writeSavedPlans(m.Run())))
}
