package util

import "net/url"

// RedactURL replaces the userinfo (username:password) in a URL string with
// "***:***" so that credentials are not exposed in logs or error messages.
// If the string cannot be parsed as a URL, "[unparseable URL]" is returned.
func RedactURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "[unparseable URL]"
	}
	if u.User != nil {
		_, hasPassword := u.User.Password()
		if hasPassword {
			u.User = url.UserPassword("***", "***")
		} else {
			u.User = url.User("***")
		}
	}
	return u.String()
}
