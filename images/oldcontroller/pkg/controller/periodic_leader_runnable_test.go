/*
Copyright 2025 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/manager"
)

var _ manager.LeaderElectionRunnable = (*periodicLeaderRunnable)(nil)

func TestPeriodicLeaderRunnableStopsOnLeadershipLoss(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &periodicLeaderRunnable{
		interval: time.Millisecond,
		reconcile: func(ctx context.Context) {
			close(started)
			<-ctx.Done()
			close(stopped)
		},
	}
	if !r.NeedLeaderElection() {
		t.Fatal("watcher must require leader election")
	}
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("watcher did not start")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("reconcile did not receive cancellation")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watcher stopped with error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("watcher did not stop after leadership loss")
	}
}

func TestPeriodicLeaderRunnableDoesNotRunBeforeInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan struct{}, 1)
	r := &periodicLeaderRunnable{interval: time.Hour, reconcile: func(context.Context) { called <- struct{}{} }}
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("watcher stopped with error: %v", err)
	}
	select {
	case <-called:
		t.Fatal("watcher ran before its interval")
	default:
	}
}
