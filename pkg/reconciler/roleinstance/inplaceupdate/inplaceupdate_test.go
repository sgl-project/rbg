/*
Copyright 2026 The RBG Authors.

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

package inplaceupdate

import (
	"context"
	"errors"
	"testing"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	podinplaceupdate "sigs.k8s.io/rbgs/pkg/inplace/pod/inplaceupdate"
)

func TestSplitComponentControllerRevisionNilInput(t *testing.T) {
	c := &realControl{}
	_, err := c.splitComponentControllerRevision(nil)
	if err == nil {
		t.Fatal("expected error for nil revision, got nil")
	}
	if !errors.Is(err, ErrNilControllerRevision) {
		t.Fatalf("expected ErrNilControllerRevision, got %v", err)
	}
}

func TestRecreateDeclinesMemberUpdatesOnlyAcrossRevisions(t *testing.T) {
	c := &realControl{}
	opts := &podinplaceupdate.UpdateOptions{ForceRecreate: true}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "target"}}
	ctx := context.Background()
	if c.CanUpdateInPlace(ctx, old, target, opts) || !c.CanUpdateInPlace(ctx, target.DeepCopy(), target, opts) {
		t.Fatal("only outdated gang members should trigger a batch rebuild")
	}
	if result := c.Update(ctx, &v1.Pod{}, old, target, opts); result.InPlaceUpdate || result.UpdateErr != nil {
		t.Fatalf("expected ordinary replacement fallback, got %+v", result)
	}
}
