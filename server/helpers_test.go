package server

import (
	"slices"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/serverclass"
)

var indexes = slices.Concat(serverclass.Indexes, queue.Indexes, Indexes)

var (
	fakes          = optest.Fake(indexes)
	fakeClient     = fakes.Client
	fakeClientWith = fakes.ClientWith
	failingReads   = fakes.FailingReads
)
