package security

import (
	"regexp"
	"strings"
	"unicode"
)

// Runs structuralSecret inspects. base64RunRE spans the base64 and
// underscore alphabet but no separator a package, version or advisory id uses
// (- . : @ ~), so an identifier splits into short runs while a base64 key
// stays whole.
var (
	base64RunRE   = regexp.MustCompile(`[A-Za-z0-9+/=_]{32,}`)
	alnumRunRE    = regexp.MustCompile(`[A-Za-z0-9]{20,}`)
	passwordMarks = "!$%&*#?"
)

// structuralSecret reports whether a structural value (an external id,
// advisory id, alias, package name, ecosystem, version or rule id) that has
// already been scrubbed still looks like a credential no redaction pattern
// recognises:
//
//   - a run of 32 or more base64 characters holding an upper-case letter, a
//     lower-case letter and a digit (an AWS secret access key);
//   - a run of 20 or more letters and digits holding all three classes;
//   - a run of 32 or more letters and digits mixing letters and digits (a
//     long hex or base36 key);
//   - a run of 16 or more digits;
//   - a whitespace-delimited word of 12 or more bytes holding a letter, a
//     digit and one of ! $ % & * # ? (a password).
//
// It never consults credential words: "jwt-go" or
// "js/insufficient-password-hash" are legitimate structural values. It is the
// structural counterpart of hasSymbolTokenRun, which stays for free text only
// because it rejects many ordinary package paths and versions.
func structuralSecret(v string) bool {
	for _, run := range base64RunRE.FindAllString(v, -1) {
		if hasUpperLowerDigit(run) {
			return true
		}
	}
	for _, run := range alnumRunRE.FindAllString(v, -1) {
		if hasUpperLowerDigit(run) || (len(run) >= 32 && hasDigitAndLetter(run)) {
			return true
		}
	}
	if digitRunRE.MatchString(v) {
		return true
	}
	for _, w := range strings.Fields(v) {
		if len(w) >= 12 && hasDigitAndLetter(w) && strings.ContainsAny(w, passwordMarks) {
			return true
		}
	}
	return false
}

func hasUpperLowerDigit(s string) bool {
	var upper, lower, digit bool
	for _, r := range s {
		switch {
		case unicode.IsUpper(r):
			upper = true
		case unicode.IsLower(r):
			lower = true
		case unicode.IsDigit(r):
			digit = true
		}
	}
	return upper && lower && digit
}
