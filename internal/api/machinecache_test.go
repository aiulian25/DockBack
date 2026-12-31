package api

import (
	"errors"
	"sync"
	"testing"
	"time"

	"dockback/internal/dockercli"
)

// FIX-069. A published machine reading is never written again. A failed
// refresh used to set the error on the entry requests were already reading;
// run with -race, these fail on that write.

const cachedNode = "n1"

func serverWithAReading(t *testing.T) (*Server, *machineEntry) {
	t.Helper()
	s := &Server{store: testStore(t), machines: newMachineCache()}
	s.machineStore(cachedNode, &dockercli.MachineInfo{}, nil)
	return s, s.machineLoad(cachedNode)
}

func TestAFailedRefreshLeavesThePublishedReadingAsItWas(t *testing.T) {
	s, published := serverWithAReading(t)
	readAt, info := published.at, published.info
	unavailable := errors.New("unavailable")

	var readers sync.WaitGroup
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			// What the handler does with the entry it loaded, outside the lock.
			if published.err != nil || published.info != info || !published.at.Equal(readAt) {
				t.Error("the published reading changed under a reader")
			}
		}()
	}
	s.machineStore(cachedNode, nil, unavailable)
	readers.Wait()

	if published.err != nil {
		t.Fatal("the reading a request already holds must stay whole")
	}
	next := s.machineLoad(cachedNode)
	if !errors.Is(next.err, unavailable) || next.info != info || !next.at.Equal(readAt) {
		t.Errorf("the next read must show the error beside the last good reading and its time: %+v", next)
	}
}

func TestASuccessfulRefreshClearsTheError(t *testing.T) {
	s, _ := serverWithAReading(t)
	s.machineStore(cachedNode, nil, errors.New("unavailable"))
	before := s.machineLoad(cachedNode)

	fresh := &dockercli.MachineInfo{}
	s.machineStore(cachedNode, fresh, nil)

	after := s.machineLoad(cachedNode)
	if after.err != nil || after.info != fresh || after.at.Before(before.at) {
		t.Errorf("a good reading replaces the failed one: %+v", after)
	}
	if before.err == nil {
		t.Error("the entry read before the refresh keeps what it said")
	}
}

func TestReadsAndRefreshesMayOverlap(t *testing.T) {
	s, _ := serverWithAReading(t)
	var work sync.WaitGroup
	for worker := range 16 {
		work.Add(1)
		go func() {
			defer work.Done()
			for range 50 {
				if worker%2 == 0 {
					s.machineStore(cachedNode, nil, errors.New("unavailable"))
					continue
				}
				entry := s.machineLoad(cachedNode)
				_ = entry.err != nil && entry.err.Error() != ""
				_ = time.Since(entry.at)
			}
		}()
	}
	work.Wait()
}
