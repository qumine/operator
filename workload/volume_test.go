package workload_test

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/workload"
)

func TestPersistentVolumeClaimHasNoOwner(t *testing.T) {
	pvc := workload.PersistentVolumeClaim(optest.Server(), resource.MustParse("10Gi"), nil)
	if len(pvc.OwnerReferences) != 0 {
		t.Error("garbage collection must never delete the data volume")
	}
}
