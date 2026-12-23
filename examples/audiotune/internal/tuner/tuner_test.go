package tuner_test

import (
	"errors"
	"strings"
	"testing"

	"example.com/audiotune/internal/domain"
	"example.com/audiotune/internal/tuner"
)

type fakeEQStore struct {
	savedPath    string
	savedContent string
	deletedPath  string
	saveErr      error
	verifyOK     bool
	verifyErr    error
	deleteErr    error
}

func (f *fakeEQStore) Save(path string, content string) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.savedPath = path
	f.savedContent = content
	return nil
}

func (f *fakeEQStore) Verify(path string, expected string) (bool, error) {
	if f.verifyErr != nil {
		return false, f.verifyErr
	}
	return f.verifyOK && path == f.savedPath && expected == f.savedContent, nil
}

func (f *fakeEQStore) Delete(path string) error {
	f.deletedPath = path
	return f.deleteErr
}

func TestExportEQProfileSuccess(t *testing.T) {
	store := &fakeEQStore{verifyOK: true}
	res, err := tuner.ExportEQProfile(domain.ProfileBalancedHiFi, 48000, "eq.txt", store)
	if err != nil {
		t.Fatalf("ExportEQProfile failed: %v", err)
	}
	if res.Path != "eq.txt" || res.SampleRateHz != 48000 || res.ByteCount == 0 {
		t.Fatalf("unexpected export result: %+v", res)
	}
	if !strings.Contains(store.savedContent, "Preamp:") || store.deletedPath != "" {
		t.Fatalf("expected verified save without deletion; deleted=%q", store.deletedPath)
	}
}

func TestExportEQProfileCompensatesOnVerifyFailure(t *testing.T) {
	// Case 1: Verify returns false (content mismatch) -> must Delete.
	storeMismatch := &fakeEQStore{verifyOK: false}
	_, err := tuner.ExportEQProfile(domain.ProfileHeadphonePure, 48000, "bad.txt", storeMismatch)
	if !errors.Is(err, tuner.ErrEQVerifyFailed) {
		t.Fatalf("expected ErrEQVerifyFailed, got %v", err)
	}
	if storeMismatch.deletedPath != "bad.txt" {
		t.Fatalf("expected compensating Delete(bad.txt), got %q", storeMismatch.deletedPath)
	}

	// Case 2: Verify returns I/O error -> must Delete.
	ioErr := errors.New("disk read fault")
	storeIO := &fakeEQStore{verifyErr: ioErr}
	_, err = tuner.ExportEQProfile(domain.ProfileLowLatency, 96000, "iofail.txt", storeIO)
	if !errors.Is(err, ioErr) {
		t.Fatalf("expected ioErr, got %v", err)
	}
	if storeIO.deletedPath != "iofail.txt" {
		t.Fatalf("expected compensating Delete(iofail.txt), got %q", storeIO.deletedPath)
	}
}
