package handler

import "fmt"

// secretPlaceholder stands in for stored secrets in responses. Posting it back
// keeps the stored value.
const secretPlaceholder = "********"

func maskSecret(v string) string {
	if v == "" {
		return ""
	}
	return secretPlaceholder
}

// keepsSecretForNewTarget reports a patch that would send the stored secret to a
// different destination without the caller entering it again.
func keepsSecretForNewTarget(patch map[string]any, secretKey, stored, targetKey string, current any) bool {
	next, changes := patch[targetKey]
	if stored == "" || !changes || fmt.Sprint(next) == fmt.Sprint(current) {
		return false
	}
	v, given := patch[secretKey]
	return !given || v == secretPlaceholder
}

func dropPlaceholder(patch map[string]any, key string) {
	if patch[key] == secretPlaceholder {
		delete(patch, key)
	}
}
