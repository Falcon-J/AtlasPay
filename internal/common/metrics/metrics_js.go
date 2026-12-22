package metrics

import "time"

// The browser build of the checkout simulator has nothing to scrape, so these
// are no-ops there. Leaving out the Prometheus client keeps the download small.

func RecordOrder(string, float64)                 {}
func RecordPayment(string, string, time.Duration) {}
func RecordSaga(string, string, time.Duration)    {}
func RecordSagaCompensation(string, string)       {}
