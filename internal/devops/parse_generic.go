package devops

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ErrReportTooLarge reports an encoded report over MaxIngestBytes.
var ErrReportTooLarge = fmt.Errorf("devops: report exceeds %d bytes", MaxIngestBytes)

// ParseGenericJSON decodes one native lotan.devops.report/v1 JSON document
// and validates it with ValidateReport. Input over MaxIngestBytes, unknown
// fields and trailing data are rejected.
func ParseGenericJSON(r io.Reader) (Report, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxIngestBytes+1))
	if err != nil {
		return Report{}, fmt.Errorf("devops: read report: %w", err)
	}
	if len(data) > MaxIngestBytes {
		return Report{}, ErrReportTooLarge
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var rep Report
	if err := dec.Decode(&rep); err != nil {
		return Report{}, fmt.Errorf("%w: decode: %w", ErrInvalidReport, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Report{}, fmt.Errorf("%w: trailing data after report", ErrInvalidReport)
	}
	if err := ValidateReport(rep); err != nil {
		return Report{}, err
	}
	return rep, nil
}
