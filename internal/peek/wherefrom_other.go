//go:build !darwin

package peek

func extractWhereFromDomain(_ string) string {
	return ""
}
