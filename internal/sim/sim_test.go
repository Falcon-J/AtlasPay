package sim

import (
	"flag"
	"os"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/atlaspay/platform/internal/common/logger"
)

var seeds = flag.Int("seeds", 5000, "number of schedules to explore")

func TestMain(m *testing.M) {
	logger.Discard()
	flag.Parse()
	os.Exit(m.Run())
}

func TestNoScheduleBreaksCheckout(t *testing.T) {
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		next     atomic.Int64
		faults   int
		outcomes = map[string]int{}
		broken   *Result
	)
	for i := 0; i < runtime.GOMAXPROCS(0); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for seed := next.Add(1); seed <= int64(*seeds); seed = next.Add(1) {
				result := Run(Options{Seed: seed})
				mu.Lock()
				faults += result.Faults
				for _, p := range result.Purchases {
					outcomes[p.Status]++
				}
				if result.Violation != "" && (broken == nil || len(result.Steps) < len(broken.Steps)) {
					broken = &result
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if broken != nil {
		for _, s := range broken.Steps {
			t.Logf("%7dms %-9s %s -> %s [%s] %s", s.AtMS, s.Kind, s.From, s.To, s.Order, s.Text)
		}
		t.Fatalf("seed %d: %s", broken.Seed, broken.Violation)
	}
	// Guard against a simulation that passes because it explores nothing.
	for _, status := range []string{"confirmed", "failed", "cancelled"} {
		if outcomes[status] == 0 {
			t.Errorf("no purchase ended %s; outcomes=%v", status, outcomes)
		}
	}
	t.Logf("%d schedules, %d injected faults, outcomes %v", *seeds, faults, outcomes)
}

// Each safeguard has to earn its place: remove it and some schedule breaks.
func TestRemovingAnySafeguardIsCaught(t *testing.T) {
	for _, safeguard := range Safeguards {
		t.Run(string(safeguard), func(t *testing.T) {
			ran, failed, shortest := Search(safeguard, 1, 3000)
			if shortest == nil {
				t.Fatalf("%d schedules passed without %s", ran, safeguard)
			}
			t.Logf("%d of %d schedules fail; shortest is seed %d (%d steps): %s", failed, ran, shortest.Seed, len(shortest.Steps), shortest.Violation)
		})
	}
}

func TestSameSeedSameTrace(t *testing.T) {
	for seed := int64(1); seed <= 200; seed++ {
		if first, second := Run(Options{Seed: seed}), Run(Options{Seed: seed}); !reflect.DeepEqual(first, second) {
			t.Fatalf("seed %d is not repeatable", seed)
		}
	}
}
