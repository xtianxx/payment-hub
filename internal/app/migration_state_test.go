package app

import (
	"errors"
	"testing"
)

func TestValidateMigrationStateRequiresExactKnownVersions(t *testing.T) {
	valid := map[int64]bool{1: true, 2: true, 3: true, 4: true, 5: true, 6: true}
	if err := validateMigrationState(valid); err != nil {
		t.Fatal("known applied migration set 1-6 was rejected")
	}

	cases := []struct {
		name   string
		latest map[int64]bool
	}{
		{name: "missing 1", latest: map[int64]bool{2: true, 3: true, 4: true, 5: true, 6: true}},
		{name: "missing 2", latest: map[int64]bool{1: true, 3: true, 4: true, 5: true, 6: true}},
		{name: "missing 3", latest: map[int64]bool{1: true, 2: true, 4: true, 5: true, 6: true}},
		{name: "missing 4", latest: map[int64]bool{1: true, 2: true, 3: true, 5: true, 6: true}},
		{name: "missing 5", latest: map[int64]bool{1: true, 2: true, 3: true, 4: true, 6: true}},
		{name: "missing 6", latest: map[int64]bool{1: true, 2: true, 3: true, 4: true, 5: true}},
		{name: "unapplied 1", latest: map[int64]bool{1: false, 2: true, 3: true, 4: true, 5: true, 6: true}},
		{name: "unapplied 2", latest: map[int64]bool{1: true, 2: false, 3: true, 4: true, 5: true, 6: true}},
		{name: "unapplied 3", latest: map[int64]bool{1: true, 2: true, 3: false, 4: true, 5: true, 6: true}},
		{name: "unapplied 4", latest: map[int64]bool{1: true, 2: true, 3: true, 4: false, 5: true, 6: true}},
		{name: "unapplied 5", latest: map[int64]bool{1: true, 2: true, 3: true, 4: true, 5: false, 6: true}},
		{name: "unapplied 6", latest: map[int64]bool{1: true, 2: true, 3: true, 4: true, 5: true, 6: false}},
		{name: "unknown 7", latest: map[int64]bool{1: true, 2: true, 3: true, 4: true, 5: true, 6: true, 7: true}},
		{name: "version zero", latest: map[int64]bool{0: true, 1: true, 2: true, 3: true, 4: true, 5: true, 6: true}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateMigrationState(tc.latest); !errors.Is(err, errMigrationState) {
				t.Fatal("invalid migration state did not return errMigrationState")
			}
		})
	}
}
