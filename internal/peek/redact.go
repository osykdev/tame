package peek

import (
	"regexp"
	"strings"
)

var (
	// Korean Resident Registration Number (e.g. 990126-1234567)
	reKoreanRRN = regexp.MustCompile(`\b\d{6}[-\s]?[1-8]\d{6}\b`)
	// Korean mobile & landline phone numbers (010-1234-5678, 02-123-4567, +82-10-...)
	rePhone = regexp.MustCompile(`(?:\+82[-\s.]?10|01[016789]|0[2-6][1-5]?)[-\s.]\d{3,4}[-\s.]\d{4}\b`)
	// Email addresses
	reEmail = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	// 16-digit card numbers (with spaces or dashes)
	reCardNumber = regexp.MustCompile(`\b\d{4}[-\s]\d{4}[-\s]\d{4}[-\s]\d{4}\b`)
	// Bank account-like dashed digit runs (3-6-4 or 3-3-6 etc., total >= 11 digits)
	reBankAcct = regexp.MustCompile(`\b\d{3,4}-\d{2,6}-\d{4,7}(?:-\d{1,3})?\b`)
	// API keys / secrets (OpenAI sk-..., Google AIza..., GitHub ghp_/github_pat_...)
	reAPIKey = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_\-]{16,}|AIza[0-9A-Za-z_\-]{20,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16})\b`)
)

// RedactPII masks personally identifiable information and secrets locally before any
// extracted text snippet is sent to an external LLM.
func RedactPII(s string) string {
	if s == "" {
		return ""
	}
	out := reAPIKey.ReplaceAllString(s, "[SECRET]")
	out = reKoreanRRN.ReplaceAllString(out, "[RRN]")
	out = reCardNumber.ReplaceAllString(out, "[CARD]")
	out = rePhone.ReplaceAllString(out, "[PHONE]")
	out = reEmail.ReplaceAllString(out, "[EMAIL]")
	out = reBankAcct.ReplaceAllString(out, "[ACCT]")
	return strings.TrimSpace(out)
}
