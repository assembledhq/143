package main

import (
	"strings"
	"unicode"
)

type category string

const (
	categoryEmail         category = "an email address"
	categoryPersonName    category = "a person's name"
	categoryAccountHandle category = "a username or login"
	categoryIPAddress     category = "an IP address"
	categoryUserAgent     category = "a user agent"
	categoryPhone         category = "a phone number"
	categoryPostalAddress category = "a postal address"
	categorySensitiveID   category = "a government, financial, or birth-date identifier"
)

var (
	nameQualifiers = set(
		"first", "last", "given", "family", "middle", "display", "real", "legal", "preferred",
		"user", "author", "sender", "recipient", "customer", "person", "contact", "assignee",
		"reviewer", "requester", "member", "committer", "creator", "invitee", "inviter",
	)
	handleQualifiers = set("user", "slack", "github", "twitter")
	clientQualifiers = set("remote", "client", "visitor", "caller", "real")
	postalQualifiers = set("street", "home", "mailing", "postal", "billing", "shipping", "residential")
)

// A rule matches the trailing words of a name. When qualifiers is set, the
// word before them must be a qualifier, or absent if bare is true.
type rule struct {
	words      []string
	qualifiers map[string]bool
	bare       bool
	category   category
}

var rules = []rule{
	{words: []string{"email"}, category: categoryEmail},
	{words: []string{"email", "address"}, category: categoryEmail},
	{words: []string{"phone"}, category: categoryPhone},
	{words: []string{"phone", "number"}, category: categoryPhone},
	{words: []string{"mobile", "number"}, category: categoryPhone},
	{words: []string{"name"}, qualifiers: nameQualifiers, category: categoryPersonName},
	{words: []string{"surname"}, category: categoryPersonName},
	{words: []string{"nickname"}, category: categoryPersonName},
	{words: []string{"login"}, category: categoryAccountHandle},
	{words: []string{"username"}, category: categoryAccountHandle},
	{words: []string{"handle"}, qualifiers: handleQualifiers, category: categoryAccountHandle},
	{words: []string{"user", "agent"}, category: categoryUserAgent},
	{words: []string{"useragent"}, category: categoryUserAgent},
	{words: []string{"ip"}, qualifiers: clientQualifiers, bare: true, category: categoryIPAddress},
	{words: []string{"ip", "address"}, qualifiers: clientQualifiers, bare: true, category: categoryIPAddress},
	{words: []string{"addr"}, qualifiers: clientQualifiers, category: categoryIPAddress},
	{words: []string{"address"}, qualifiers: clientQualifiers, category: categoryIPAddress},
	{words: []string{"forwarded", "for"}, category: categoryIPAddress},
	{words: []string{"address"}, qualifiers: postalQualifiers, category: categoryPostalAddress},
	{words: []string{"postal", "code"}, category: categoryPostalAddress},
	{words: []string{"zip", "code"}, category: categoryPostalAddress},
	{words: []string{"ssn"}, category: categorySensitiveID},
	{words: []string{"passport"}, category: categorySensitiveID},
	{words: []string{"dob"}, category: categorySensitiveID},
	{words: []string{"birthdate"}, category: categorySensitiveID},
	{words: []string{"date", "of", "birth"}, category: categorySensitiveID},
	{words: []string{"card", "number"}, category: categorySensitiveID},
}

// classifyName reports which kind of personal data an identifier or field key
// names. It matches the trailing words, so "user_email" and "githubLogin" match
// while "email_domain", "login_method", and "slack_user_id" (metadata about, or
// a reference to, the data) do not.
func classifyName(name string) (category, bool) {
	words := splitWords(name)
	for _, r := range rules {
		if r.matches(words) {
			return r.category, true
		}
	}
	return "", false
}

func (r rule) matches(words []string) bool {
	n, k := len(words), len(r.words)
	if n < k {
		return false
	}
	for i, want := range r.words {
		got := words[n-k+i]
		if got != want && (i < k-1 || got != want+"s") {
			return false
		}
	}
	if r.qualifiers == nil {
		return true
	}
	if n == k {
		return r.bare
	}
	return r.qualifiers[words[n-k-1]]
}

// splitWords lowercases an identifier and splits it on underscores, dashes,
// dots, and camelCase boundaries, keeping acronyms together:
// "remoteIPAddr" → [remote ip addr].
func splitWords(name string) []string {
	var words []string
	for _, part := range strings.FieldsFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		runes := []rune(part)
		start := 0
		for i := 1; i < len(runes); i++ {
			lowerToUpper := unicode.IsLower(runes[i-1]) && unicode.IsUpper(runes[i])
			acronymEnd := unicode.IsUpper(runes[i-1]) && unicode.IsUpper(runes[i]) && i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if lowerToUpper || acronymEnd {
				words = append(words, strings.ToLower(string(runes[start:i])))
				start = i
			}
		}
		words = append(words, strings.ToLower(string(runes[start:])))
	}
	return words
}

func set(values ...string) map[string]bool {
	m := make(map[string]bool, len(values))
	for _, v := range values {
		m[v] = true
	}
	return m
}
