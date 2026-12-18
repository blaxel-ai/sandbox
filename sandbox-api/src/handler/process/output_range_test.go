package process

import (
	"errors"
	"testing"
)

func TestPlanRange(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		size, retained, offset, limit int64
		wantOffset, wantLength        int64
		wantTruncated, wantPastEnd    bool
	}{
		{name: "whole output", size: 100, offset: -1, wantLength: 100},
		{name: "a page", size: 100, offset: 10, limit: 20, wantOffset: 10, wantLength: 20},
		{name: "limit past the end", size: 100, offset: 90, limit: 20, wantOffset: 90, wantLength: 10},
		{name: "offset at the end", size: 100, offset: 100, wantOffset: 100},
		{name: "offset past the end", size: 100, offset: 101, wantPastEnd: true},
		{name: "default starts at the retained byte", size: 100, retained: 40, offset: -1, wantOffset: 40, wantLength: 60},
		{name: "released offset is truncated", size: 100, retained: 40, offset: 10, wantOffset: 40, wantLength: 60, wantTruncated: true},
		// The head was released between the size and the retained lookups.
		{name: "retained past the size read before it", size: 100, retained: 4096, offset: -1, wantOffset: 100},
		{name: "retained past the size, explicit offset", size: 100, retained: 4096, offset: 50, wantOffset: 100, wantTruncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := planRange(tc.size, tc.retained, tc.offset, tc.limit)
			if tc.wantPastEnd {
				if !errors.Is(err, ErrOffsetPastEnd) || r.Size != tc.size {
					t.Fatalf("err %v, range %+v", err, r)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.Offset != tc.wantOffset || r.Length != tc.wantLength || r.Truncated != tc.wantTruncated {
				t.Fatalf("got offset %d length %d truncated %v", r.Offset, r.Length, r.Truncated)
			}
			if r.Length < 0 || r.Retained > r.Size {
				t.Fatalf("impossible range %+v", r)
			}
		})
	}
}

func TestHeadFromResident(t *testing.T) {
	const page = 4096
	for _, tc := range []struct {
		size, resident, want int64
	}{
		{size: 10_000, resident: 12_288, want: 0}, // nothing released: the last page counts whole
		{size: 3 * page, resident: 3 * page, want: 0},
		{size: 10 * page, resident: 4 * page, want: 6 * page},         // a page-aligned head
		{size: 10*page + 100, resident: 4*page + 100, want: 6 * page}, // partial last page
		{size: 10*page + 100, resident: 5 * page, want: 6 * page},     // last page allocated whole
		{size: 100, resident: 0, want: 100},                           // never past the size
	} {
		if got := headFromResident(tc.size, tc.resident, page); got != tc.want {
			t.Errorf("headFromResident(%d, %d) = %d, want %d", tc.size, tc.resident, got, tc.want)
		}
	}
}
