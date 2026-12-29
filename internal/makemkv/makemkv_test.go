package makemkv

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestParseRobotSparseAndQuoted(t *testing.T) {
	raw := `CINFO:1,6209,"Blu-ray disc"
CINFO:2,0,"House of the Dragon, The Complete Third Season: Disc 1"
CINFO:32,0,"HOUSE_OF_THE_DRAGON_S3_D1"
CINFO:61,0,"1fac30db9a1b25577584bab0eb37668510f9b9dd"
MSG:3015,0,2,"Title #7 (0:21:51) was skipped due to navigation error","Title #%1 skipped"
TINFO:4,8,0,"10"
TINFO:4,9,0,"1:05:39"
TINFO:4,11,0,"16807077888"
TINFO:4,16,0,"00901.mpls"
TINFO:4,26,0,"1156"
TINFO:7,8,0,"1"
TINFO:8,9,0,"0:60:00"
TINFO:9,9,0,"0:00:60"
TINFO:15,9,0,"1:23:45"
`
	res, err := parseRobot(raw)
	if err != nil {
		t.Fatalf("parseRobot error: %v", err)
	}
	if res.Label != "House of the Dragon, The Complete Third Season: Disc 1" {
		t.Fatalf("unexpected label: %q", res.Label)
	}
	if res.AltLabel != "HOUSE_OF_THE_DRAGON_S3_D1" {
		t.Fatalf("unexpected alt label: %q", res.AltLabel)
	}
	if res.GlobalDiscID != "1FAC30DB9A1B25577584BAB0EB37668510F9B9DD" {
		t.Fatalf("unexpected GID: %q", res.GlobalDiscID)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("expected 1 warning, got %v", res.Warnings)
	}
	if len(res.Titles) != 2 || res.Titles[0].Number != 4 || res.Titles[1].Number != 15 {
		t.Fatalf("unexpected sparse titles: %+v", res.Titles)
	}
	if res.Titles[0].Seconds != 3939 || res.Titles[0].Source != "00901.mpls" || res.Titles[0].Size != 16807077888 {
		t.Fatalf("unexpected title 4 fields: %+v", res.Titles[0])
	}
}

func TestParseRobotDiscID(t *testing.T) {
	const raw = `CINFO:2,0,"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
CINFO:30,0,"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
TINFO:0,9,0,"0:20:00"
`
	for id, want := range map[string]string{
		`CINFO:61,0,"cccccccccccccccccccccccccccccccccccccccc"`: strings.Repeat("C", 40),
		`CINFO:61,0,"invalid"`: strings.Repeat("A", 40),
		"":                     strings.Repeat("A", 40),
	} {
		got, err := parseRobot(raw + id)
		if err != nil || got.GlobalDiscID != want {
			t.Errorf("with %q got ID %q, %v, want %q", id, got.GlobalDiscID, err, want)
		}
	}
}

func TestParseProgress(t *testing.T) {
	cur, tot, ok := parsePRGV("PRGV:32768,16384,65536")
	if !ok || cur != 50 || tot != 25 {
		t.Fatalf("parsePRGV = (%v, %v, %v), want (50, 25, true)", cur, tot, ok)
	}
	for _, line := range []string{
		"PRGV:NaN,1,2", "PRGV:1,NaN,2", "PRGV:1,2,NaN",
		"PRGV:-Inf,1,2", "PRGV:1,Inf,2", "PRGV:1,2,+Inf",
		"PRGV:1,2", "PRGV:1,2,0",
	} {
		if _, _, ok := parsePRGV(line); ok {
			t.Errorf("accepted invalid progress %q", line)
		}
	}
	msg, ok := parsePRGT(`PRGT:5024,0,"Saving to MKV file"`)
	if !ok || msg != "Saving to MKV file" {
		t.Fatalf("parsePRGT = (%q, %v)", msg, ok)
	}
}

func TestValidateExtractionOutput(t *testing.T) {
	const saved = `MSG:5005,128,1,"1 titles saved","%1 titles saved","1"`
	if err := ValidateExtractionOutput(saved); err != nil {
		t.Fatalf("expected valid extraction output, got %v", err)
	}
	if err := ValidateExtractionOutput(saved + "\n" + `MSG:5003,0,0,"Failed to save title 0"`); err == nil || !strings.Contains(err.Error(), "MSG:5003") {
		t.Fatalf("expected MSG:5003 to override save confirmation, got %v", err)
	}
	if err := ValidateExtractionOutput(`MSG:5005,128,1,"0 titles saved","%1 titles saved","0"`); err == nil {
		t.Fatal("expected error when 0 titles saved")
	}
}

func TestMapDVDSource(t *testing.T) {
	scan := []model.Title{
		{Number: 0, Seconds: 1309, Source: "01"},
		{Number: 4, Seconds: 1309, Source: "05"},
	}
	mapped, err := MapDVDSource(model.Title{Number: 5, Seconds: 1309}, nil, scan)
	if err != nil || mapped.Number != 4 {
		t.Fatalf("expected exact title 5 -> MakeMKV 4, got %+v, err=%v", mapped, err)
	}
	// If only title 1 is available and user explicitly asks for title 5, must error instead of substituting 1.
	if _, err := MapDVDSource(model.Title{Number: 5, Seconds: 1309}, nil, scan[:1]); err == nil || !strings.Contains(err.Error(), "0 matching") {
		t.Fatalf("expected missing title 5 error, got %v", err)
	}
	// If MakeMKV outputs both physical aliases [1, 5], prefer title.Number (1 -> MakeMKV 0) cleanly.
	mappedAlias, err := MapDVDSource(model.Title{Number: 1, Seconds: 1309}, []int{1, 5}, scan)
	if err != nil || mappedAlias.Number != 0 {
		t.Fatalf("expected alias [1,5] to prefer title 1 -> MakeMKV 0, got %+v err=%v", mappedAlias, err)
	}
	// Duplicate matches sharing the same physical source (e.g. multi-angle) must still error.
	dupAngleScan := []model.Title{
		{Number: 0, Seconds: 1309, Source: "01"},
		{Number: 1, Seconds: 1309, Source: "01"},
	}
	if _, err := MapDVDSource(model.Title{Number: 1, Seconds: 1309}, []int{1, 5}, dupAngleScan); err == nil || !strings.Contains(err.Error(), "2 matching") || !strings.Contains(err.Error(), "duplicate angles") {
		t.Fatalf("expected duplicate angle error, got %v", err)
	}
}

func TestRobotTrailingBackslash(t *testing.T) {
	raw := `CINFO:2,0,"Title\\"
MSG:3015,0,1,"dir\\","fmt","1"
TINFO:0,9,0,"0:20:00"`
	got, err := parseRobot(raw)
	if err != nil || got.Label != `Title\` || len(got.Warnings) != 1 || got.Warnings[0] != `dir\` {
		t.Fatalf("label %q warnings %q: %v", got.Label, got.Warnings, err)
	}
	for _, line := range []string{`MSG:5005,128,1,"dir\\","fmt","1"`, `MSG:5005,128,1,"dir\","fmt","1"`} {
		if err := ValidateExtractionOutput(line); err != nil {
			t.Errorf("%s: %v", line, err)
		}
	}
	if err := ValidateExtractionOutput(`MSG:5005,128,1,"dir\\","fmt","0"`); err == nil {
		t.Fatal("accepted zero saved titles")
	}
	if msg, ok := parsePRGT(`PRGT:1,0,"Save \"a,b\" to C:\Movies"`); !ok || msg != `Save "a,b" to C:\Movies` {
		t.Fatalf("escaped quote: %q", msg)
	}
}

func TestInvalidDurationComponents(t *testing.T) {
	for _, stamp := range []string{
		"-1:00:00", "0:-1:00", "0:01:-1", "0:60:00", "0:00:60",
		"0:00:NaN", "0:00:Inf", "0:00:-Inf", "0:00:1e40", "9223372036854775807:00:00",
	} {
		if got, err := ParseSeconds(stamp); err == nil {
			t.Errorf("%q accepted as %d", stamp, got)
		}
	}
	if got, err := ParseSeconds("1:02:03.999"); err != nil || got != 3723 {
		t.Fatal(got, err)
	}
	if got, err := ParseSeconds("0:59:59.999"); err != nil || got != 3599 {
		t.Fatal(got, err)
	}
}

func TestInfoCallerDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), -time.Second)
	defer cancel()
	_, err := (&ExecRunner{command: []string{"sh"}}).Info(ctx, "drive")
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "power cycle") {
		t.Fatalf("caller deadline: %v", err)
	}
}
