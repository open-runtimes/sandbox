//go:build !linux

package main

import "errors"

// tracker exists only on Linux, which has inotify; elsewhere every capture
// walks.
// syncPrefix names the Linux tracker's sync markers.
const syncPrefix = ".sandbox-persist-sync-"

type tracker struct{}

func newTracker(string, func(string) bool) (*tracker, error) {
	return nil, errors.New("change tracking needs inotify")
}

func (t *tracker) watch(string)                      {}
func (t *tracker) started()                          {}
func (t *tracker) run()                              {}
func (t *tracker) usable() bool                      { return false }
func (t *tracker) take() (map[string]struct{}, int)  { return nil, 0 }
func (t *tracker) giveBack(map[string]struct{})      {}
func (t *tracker) carriedPaths() map[string]struct{} { return nil }
func (t *tracker) reseed(int, *plan) bool            { return false }
func (t *tracker) rebase()                           {}
func (t *tracker) close()                            {}
