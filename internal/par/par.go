// Package par runs independent calls in parallel with a bound, keeping results in order.
package par

import "sync"

// Do runs fn(0) … fn(n-1), at most limit at a time, and returns the error of the lowest index that
// failed. Each AWS read is a round trip of a few hundred milliseconds, so many of them one by one
// add up to minutes.
func Do(n, limit int, fn func(i int) error) error {
	errs := make([]error, n)
	sem := make(chan struct{}, max(limit, 1))
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			errs[i] = fn(i)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
