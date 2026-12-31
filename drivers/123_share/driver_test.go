package _123Share

import (
	"context"
	"testing"

	_123 "github.com/OpenListTeam/OpenList/v4/drivers/123"
	_123_open "github.com/OpenListTeam/OpenList/v4/drivers/123_open"
)

func TestInitReferenceClearsPreviousReference(t *testing.T) {
	d := &Pan123Share{}
	pan := &_123.Pan123{}
	open := &_123_open.Open123{}

	if err := d.InitReference(pan); err != nil {
		t.Fatalf("init 123 pan reference failed: %+v", err)
	}
	if d.ref != pan || d.refOpen != nil {
		t.Fatalf("expected only 123 pan reference, got ref=%p refOpen=%p", d.ref, d.refOpen)
	}

	if err := d.InitReference(open); err != nil {
		t.Fatalf("init 123 open reference failed: %+v", err)
	}
	if d.ref != nil || d.refOpen != open {
		t.Fatalf("expected only 123 open reference after switching, got ref=%p refOpen=%p", d.ref, d.refOpen)
	}

	if err := d.InitReference(pan); err != nil {
		t.Fatalf("switch back to 123 pan reference failed: %+v", err)
	}
	if d.ref != pan || d.refOpen != nil {
		t.Fatalf("expected 123 open reference to be cleared after switching back, got ref=%p refOpen=%p", d.ref, d.refOpen)
	}
}

func TestDropClearsAllReferences(t *testing.T) {
	d := &Pan123Share{
		ref:     &_123.Pan123{},
		refOpen: &_123_open.Open123{},
	}

	if err := d.Drop(context.Background()); err != nil {
		t.Fatalf("drop failed: %+v", err)
	}
	if d.ref != nil || d.refOpen != nil {
		t.Fatalf("drop should clear all references, got ref=%p refOpen=%p", d.ref, d.refOpen)
	}
}
