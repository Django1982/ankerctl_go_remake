package handler

// secretPlaceholder stands in for stored secrets in responses. Posting it back
// keeps the stored value.
const secretPlaceholder = "********"

func maskSecret(v string) string {
	if v == "" {
		return ""
	}
	return secretPlaceholder
}

func dropPlaceholder(patch map[string]any, key string) {
	if patch[key] == secretPlaceholder {
		delete(patch, key)
	}
}
