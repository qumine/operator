package scenario

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/location"
)

// unreachableName is the bucket no location can reach.
const unreachableName = "unreachable"

var unreachable = &unreachableBucket{}

// unreachableBucket fails every check with another error text, as a reset
// connection does, whose error names its local port.
type unreachableBucket struct {
	location.Bucket
	checks atomic.Int64
}

func (b *unreachableBucket) Check(context.Context) error {
	return fmt.Errorf("read tcp 10.0.0.7:%d->192.0.2.1:443: read: connection reset by peer", 40000+b.checks.Add(1))
}

// The status a failed check writes must not start the next check, which
// writes another error text and so on without pause. A changed spec and a
// deletion still reach the controller.
func TestUnreachableLocationIsNotCheckedInALoop(t *testing.T) {
	loc := &v1alpha1.MinecraftBackupLocation{Name: unique("unreachable"),
		Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupObjectStore, ObjectStore: &v1alpha1.ObjectStoreLocation{
			Bucket: unreachableName, CredentialsSecretRef: v1alpha1.OperatorSecretReference{Name: "backup-credentials"}}}}
	before := unreachable.checks.Load()
	mustCreate(t, loc)
	reported := func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(loc), loc); err != nil {
			return err
		}
		if c := meta.FindStatusCondition(loc.Status.Conditions, v1alpha1.BackupLocationConditionReady); c == nil ||
			c.Status != metav1.ConditionFalse || loc.Status.ObservedGeneration != loc.Generation {
			return fmt.Errorf("generation %d: %+v", loc.Generation, loc.Status)
		}
		return nil
	}
	eventually(t, "the location reports its bucket unreachable", reported)
	time.Sleep(time.Second)
	// Its creation, finalizer and recorded prefix each bring a pass.
	if n := unreachable.checks.Load() - before; n > 5 {
		t.Errorf("the bucket was checked %d times within a second", n)
	}

	update(t, loc, func(l *v1alpha1.MinecraftBackupLocation) { l.Spec.ObjectStore.Prefix = "moved" })
	eventually(t, "the changed location is checked", reported)
	if err := k8s.Delete(ctx, loc); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the location is deleted", func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(loc), loc); !apierrors.IsNotFound(err) {
			return fmt.Errorf("the location still exists: %v", err)
		}
		return nil
	})
}
