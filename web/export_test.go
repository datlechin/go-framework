package web

import "time"

func ShortenBodyDrain(drain time.Duration) (restore func()) {
	old := bodyDrainTimeout
	bodyDrainTimeout = drain

	return func() { bodyDrainTimeout = old }
}
