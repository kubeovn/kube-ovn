package util

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/validate/content"
)

const (
	labelValueHashLength = 8
)

// NormalizeLabelValue returns a deterministic label value that always satisfies
// Kubernetes label value length limits. If the input already fits, it is returned unchanged.
func NormalizeLabelValue(value string) string {
	if len(value) <= content.LabelValueMaxLength {
		return value
	}

	hash := Sha256Hash([]byte(value))[:labelValueHashLength]
	prefixLen := content.LabelValueMaxLength - labelValueHashLength - 1
	return fmt.Sprintf("%s-%s", value[:prefixLen], hash)
}
