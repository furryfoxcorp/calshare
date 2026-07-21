package imip

import (
	"errors"
	"testing"

	"github.com/emersion/go-imap/v2"
)

// fakeFlagger records which retirement action markHandled took.
type fakeFlagger struct {
	moveErr    error
	seenErr    error
	moved      bool
	markedSeen bool
}

func (f *fakeFlagger) Move(set imap.UIDSet, folder string) error {
	f.moved = true
	return f.moveErr
}

func (f *fakeFlagger) MarkSeen(set imap.UIDSet) error {
	f.markedSeen = true
	return f.seenErr
}

func TestMarkHandledMovesWhenProcessedFolderSet(t *testing.T) {
	f := &fakeFlagger{}
	markHandled(f, imap.UIDSetNum(1), "Processed", discardLogger())
	if !f.moved {
		t.Error("expected Move to be attempted")
	}
	if f.markedSeen {
		t.Error("must not fall back to Seen when Move succeeds")
	}
}

// TestMarkHandledFallsBackToSeenOnMoveFailure is the fix for the reprocess loop:
// a failed Move must not leave the message unflagged (and so refetched every
// poll); it falls back to marking the message Seen.
func TestMarkHandledFallsBackToSeenOnMoveFailure(t *testing.T) {
	f := &fakeFlagger{moveErr: errors.New("no such folder")}
	markHandled(f, imap.UIDSetNum(1), "Processed", discardLogger())
	if !f.moved {
		t.Error("expected Move to be attempted")
	}
	if !f.markedSeen {
		t.Error("expected fallback to MarkSeen when Move fails")
	}
}

func TestMarkHandledMarksSeenWhenNoProcessedFolder(t *testing.T) {
	f := &fakeFlagger{}
	markHandled(f, imap.UIDSetNum(1), "", discardLogger())
	if f.moved {
		t.Error("must not Move when no processed folder is configured")
	}
	if !f.markedSeen {
		t.Error("expected MarkSeen when no processed folder is configured")
	}
}
