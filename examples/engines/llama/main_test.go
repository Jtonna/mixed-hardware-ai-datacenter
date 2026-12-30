package llama_test

import (
	"os"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

func TestMain(m *testing.M) {
	os.Exit(llamalib.SaveAnswers("library", writeSavedPlans(m.Run())))
}
