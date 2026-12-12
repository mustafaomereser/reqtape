package mask

import (
	"path"
	"strings"
	"unicode"
)

// sensitiveNames are compared with the last word, and the last two words joined,
// of a field name: "user_email" matches, "email_verified" does not.
var sensitiveNames = map[string]bool{}

func init() {
	for name := range strings.FieldsSeq(`
		password passwd pwd pass passphrase passcode passwordhash pin otp cvv cvc
		secret token jwt apikey accesskey privatekey secretkey authorization cookie sessionid sid
		email mail phone telephone mobile gsm msisdn fax address surname
		firstname lastname fullname birthdate birthday dateofbirth
		iban cardnumber creditcard accountnumber ssn tckn tcno nationalid identitynumber passportnumber taxnumber`) {
		sensitiveNames[name] = true
	}
}

// sensitive reports whether a field should be masked because of its name. table
// is empty for anything that is not a database column.
func (m *masker) sensitive(table, name string) bool {
	if listed(m.keep, table, name) {
		return false
	}
	if listed(m.extra, table, name) {
		return true
	}
	w := words(name)
	for n := 1; n <= 3 && n <= len(w); n++ {
		if sensitiveNames[strings.Join(w[len(w)-n:], "")] {
			return true
		}
	}
	return false
}

func listed(list []string, table, name string) bool {
	table, name = strings.ToLower(table), strings.ToLower(name)
	for _, pattern := range list {
		pattern = strings.ToLower(pattern)
		target := name
		if strings.Contains(pattern, ".") {
			target = table + "." + name
		}
		if ok, _ := path.Match(pattern, target); ok {
			return true
		}
	}
	return false
}

// words splits snake_case, kebab-case, camelCase and user[password] names.
func words(name string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = nil
		}
	}
	prevLower := false
	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			prevLower = false
			continue
		}
		if unicode.IsUpper(r) && prevLower {
			flush()
		}
		prevLower = unicode.IsLower(r)
		cur = append(cur, r)
	}
	flush()
	return out
}
