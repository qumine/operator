package location

import (
	"slices"

	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/serverclass"
)

// indexes are those the location controller reads, with the class
// controller's, which one test runs beside it.
var indexes = slices.Concat(serverclass.Indexes, backup.Indexes, Indexes)

var (
	fakes        = optest.Fake(indexes)
	fakeClient   = fakes.Client
	failingReads = fakes.FailingReads
)
