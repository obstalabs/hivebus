package model

import "testing"

// WO-1: a complete diagnosis passes
func TestDiagnosisValidateAcceptsVerifiedDiagnosis(t *testing.T) {
	t.Helper()

	diagnosis := Diagnosis{
		Problem:             "The API returns 502 responses.",
		LikelyCause:         "The database connection pool is exhausted.",
		ProposedRemediation: []string{"Reduce worker fan-out.", "Raise the connection pool ceiling."},
		EvidenceIDs:         []string{"art_logs"},
		Confidence:          ConfidenceHigh,
		Verified:            true,
	}

	if err := diagnosis.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

// WO-1: unlisted confidence is invalid
func TestDiagnosisValidateRejectsUnknownConfidence(t *testing.T) {
	t.Helper()

	diagnosis := Diagnosis{
		Problem:             "The API returns 502 responses.",
		LikelyCause:         "The database connection pool is exhausted.",
		ProposedRemediation: []string{"Reduce worker fan-out."},
		EvidenceIDs:         []string{"art_logs"},
		Confidence:          Confidence("wild"),
	}

	if err := diagnosis.Validate(); err == nil {
		t.Fatal("Validate() expected an error")
	}
}

// WO-68: blank ids are not evidence
func TestDiagnosisValidateRejectsBlankEvidenceIDs(t *testing.T) {
	t.Helper()

	testCases := []struct {
		name        string
		evidenceIDs []string
	}{
		{
			name:        "empty string",
			evidenceIDs: []string{""},
		},
		{
			name:        "whitespace only",
			evidenceIDs: []string{" \t "},
		},
		{
			name:        "one blank among valid ids",
			evidenceIDs: []string{"art_logs", ""},
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			diagnosis := Diagnosis{
				Problem:             "The API returns 502 responses.",
				LikelyCause:         "The database connection pool is exhausted.",
				ProposedRemediation: []string{"Reduce worker fan-out."},
				EvidenceIDs:         tt.evidenceIDs,
				Confidence:          ConfidenceHigh,
			}

			if err := diagnosis.Validate(); err == nil {
				t.Fatal("Validate() expected an error")
			}
		})
	}
}

// WO-1: an incomplete diagnosis fails validation
func TestDiagnosisValidateRejectsMissingRequiredFields(t *testing.T) {
	t.Helper()

	testCases := []Diagnosis{
		{
			LikelyCause:         "The database connection pool is exhausted.",
			ProposedRemediation: []string{"Reduce worker fan-out."},
			EvidenceIDs:         []string{"art_logs"},
			Confidence:          ConfidenceHigh,
		},
		{
			Problem:             "The API returns 502 responses.",
			ProposedRemediation: []string{"Reduce worker fan-out."},
			EvidenceIDs:         []string{"art_logs"},
			Confidence:          ConfidenceHigh,
		},
		{
			Problem:     "The API returns 502 responses.",
			LikelyCause: "The database connection pool is exhausted.",
			EvidenceIDs: []string{"art_logs"},
			Confidence:  ConfidenceHigh,
		},
		{
			Problem:             "The API returns 502 responses.",
			LikelyCause:         "The database connection pool is exhausted.",
			ProposedRemediation: []string{"Reduce worker fan-out."},
			Confidence:          ConfidenceHigh,
		},
		{
			Problem:             "The API returns 502 responses.",
			LikelyCause:         "The database connection pool is exhausted.",
			ProposedRemediation: []string{""},
			EvidenceIDs:         []string{"art_logs"},
			Confidence:          ConfidenceHigh,
		},
		{
			Problem:             "The API returns 502 responses.",
			LikelyCause:         "The database connection pool is exhausted.",
			ProposedRemediation: []string{"Reduce worker fan-out."},
			EvidenceIDs:         []string{"art_logs"},
			MissingInfo:         []string{""},
			Confidence:          ConfidenceHigh,
		},
	}

	for _, diagnosis := range testCases {
		if err := diagnosis.Validate(); err == nil {
			t.Fatalf("Validate() expected an error for %#v", diagnosis)
		}
	}
}
