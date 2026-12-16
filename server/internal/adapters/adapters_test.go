package adapters

import (
	"testing"

	"mineru/server/internal/config"
)

// yzma 后端的在途识别数不应超过合批槽位数（多出来的只会排在信号量上），
// mock 后端不受槽位限制。
func TestInferConcurrency(t *testing.T) {
	cases := []struct {
		name    string
		backend string
		conc    int
		slots   int
		want    int
	}{
		{"yzma clamps to slots", "yzma", 8, 4, 4},
		{"yzma below slots", "yzma", 2, 4, 2},
		{"yzma single slot", "yzma", 4, 1, 1},
		{"mock unaffected", "mock", 8, 4, 8},
		{"zero concurrency", "yzma", 0, 4, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{}
			cfg.Model.Backend = tc.backend
			cfg.Model.Slots = tc.slots
			cfg.Inference.Concurrency = tc.conc
			if got := InferConcurrency(cfg); got != tc.want {
				t.Errorf("InferConcurrency = %d, want %d", got, tc.want)
			}
		})
	}
}
