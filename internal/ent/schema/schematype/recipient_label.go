package schematype

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NormalizeRecipientLabel accepts a project-local accounting identifier, not a
// login identity. Blank labels remain unassigned; labels are case-sensitive.
func NormalizeRecipientLabel(label *string) (*string, error) {
	if label == nil {
		return nil, nil
	}
	if !utf8.ValidString(*label) {
		return nil, fmt.Errorf("recipient label must be valid Unicode")
	}
	for _, r := range *label {
		if unicode.IsControl(r) {
			return nil, fmt.Errorf("recipient label cannot contain control characters")
		}
	}
	normalized := strings.TrimSpace(*label)
	if normalized == "" {
		return nil, nil
	}
	if err := ValidateRecipientLabel(normalized); err != nil {
		return nil, err
	}
	if normalized == *label {
		return label, nil
	}
	return &normalized, nil
}

// ValidateRecipientLabel protects stored labels even when a caller uses Ent
// directly. API and backup entry points normalize optional input before storage.
func ValidateRecipientLabel(label string) error {
	length := utf8.RuneCountInString(label)
	if !utf8.ValidString(label) || length < 1 || length > 64 {
		return fmt.Errorf("recipient label must contain 1 to 64 Unicode characters")
	}
	if strings.TrimSpace(label) != label {
		return fmt.Errorf("recipient label must not have leading or trailing whitespace")
	}
	for _, r := range label {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("recipient label must contain only printable characters")
		}
	}
	return nil
}
