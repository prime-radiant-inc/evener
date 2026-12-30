//go:build evenerfuzz

package openai

import "testing"

func FuzzAuthOpenAIFaultSeams(f *testing.F) {
	for i := byte(0); i < 17; i++ {
		f.Add(i)
	}
	f.Fuzz(func(t *testing.T, selector byte) {
		runAuthFaultSeamCase(t, selector)
	})
}
