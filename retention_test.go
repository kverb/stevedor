package main

import (
	"fmt"
	"os"
	"testing"
)

func fakeScratch(t *testing.T, id int, state string, size int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO jobs(id,acquisition,attempt,generation,revision,priority,fingerprint,parity,nzb)
 VALUES(?,?,?,1,1,1,'','','')`, id, id, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE jobs SET state=? WHERE id=?", state, id); err != nil {
		t.Fatal(err)
	}
	dir := fmt.Sprintf("scratch/%d/nested", id)
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(dir+"/source", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Truncate(dir+"/source", size); err != nil {
		t.Fatal(err)
	}
}

func checkScratch(t *testing.T, running map[int]bool, want ...int) {
	t.Helper()
	for range 2 {
		if err := cleanup(running); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir("scratch")
		if err != nil || len(entries) != len(want) {
			t.Fatalf("scratch %v want %v err %v", entries, want, err)
		}
		for _, id := range want {
			if _, err = os.Stat(fmt.Sprintf("scratch/%d/nested/source", id)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestScratchRetention(t *testing.T) {
	fixture(t)
	fakeScratch(t, 9, "failed", 5)
	fakeScratch(t, 8, "complete", 5)
	for i, state := range []string{"failed", "cancelled", "complete", "failed", "failed"} {
		fakeScratch(t, i+1, state, 1)
	}
	fakeScratch(t, 6, "paused", retainedBytes)
	fakeScratch(t, 7, "cancelled", retainedBytes)
	checkScratch(t, map[int]bool{7: true}, 1, 2, 3, 4, 5, 6, 7)
	checkScratch(t, nil, 6, 7)
}

func TestScratchBytes(t *testing.T) {
	fixture(t)
	fakeScratch(t, 1, "failed", 1)
	fakeScratch(t, 2, "failed", retainedBytes-1)
	fakeScratch(t, 3, "failed", 1)
	fakeScratch(t, 4, "waiting", retainedBytes)
	fakeScratch(t, 5, "committing", retainedBytes)
	checkScratch(t, nil, 2, 3, 4, 5)
	fakeScratch(t, 6, "failed", retainedBytes+1)
	checkScratch(t, nil, 4, 5)
}
