package runtime

import (
	"slices"
	"strings"
	"testing"
)

// WO-418@v2: entry builds one token file entry with the given hash tag and extra fields.
func grantEntry(id, hashTag, extra string) string {
	entry := `{"id":"` + id + `","key_hash":"` + HashToken(hashTag) + `","role":"worker"`
	if extra != "" {
		entry += "," + extra
	}
	return entry + "}"
}

// WO-418@v2: handles, channel_roles and capabilities are what the operator grants an ID.
func TestTokenFileGrants(t *testing.T) {
	const full = `"handles":[{"handle":"architect"},{"handle":"reviewer","repository":"github.com/obstalabs/hivebus"}],` +
		`"channel_roles":["ops","release"],"capabilities":["repo_status"]`
	const reordered = `"capabilities":["repo_status"],"channel_roles":["release","ops"],` +
		`"handles":[{"handle":"reviewer","repository":"github.com/obstalabs/hivebus"},{"handle":"architect"}]`

	accepted := map[string][]string{
		"all three":                      {grantEntry("a", "1", full)},
		"two keys, same grants":          {grantEntry("a", "1", full), grantEntry("a", "2", reordered)},
		"one handle, two repositories":   {grantEntry("a", "1", `"handles":[{"handle":"h","repository":"r1"}]`), grantEntry("b", "2", `"handles":[{"handle":"h","repository":"r2"}]`)},
		"with and without a repository":  {grantEntry("a", "1", `"handles":[{"handle":"h"}]`), grantEntry("b", "2", `"handles":[{"handle":"h","repository":"r"}]`)},
		"an omitted and an empty list":   {grantEntry("a", "1", ""), grantEntry("a", "2", `"handles":[],"channel_roles":[],"capabilities":[]`)},
		"two IDs, the same capabilities": {grantEntry("a", "1", `"capabilities":["c"]`), grantEntry("b", "2", `"capabilities":["c"]`)},
	}
	for name, entries := range accepted {
		if _, err := ParseKeyStore([]byte("[" + strings.Join(entries, ",") + "]")); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	refused := []struct {
		name, want string
		entries    []string
	}{
		{"the same pair on two IDs", "both hold handle", []string{
			grantEntry("a", "1", `"handles":[{"handle":"h","repository":"r"}]`),
			grantEntry("b", "2", `"handles":[{"handle":"h","repository":"r"}]`)}},
		{"two keys, different capabilities", "differ in grants", []string{
			grantEntry("a", "1", `"capabilities":["c"]`), grantEntry("a", "2", "")}},
		{"two keys, different handles", "differ in grants", []string{
			grantEntry("a", "1", `"handles":[{"handle":"h"}]`), grantEntry("a", "2", `"handles":[{"handle":"i"}]`)}},
		{"two keys, different channel roles", "differ in grants", []string{
			grantEntry("a", "1", `"channel_roles":["ops"]`), grantEntry("a", "2", `"channel_roles":["dev"]`)}},
		{"a handle pair without a handle", "handle", []string{grantEntry("a", "1", `"handles":[{"repository":"r"}]`)}},
		{"an empty capability", "capabilities", []string{grantEntry("a", "1", `"capabilities":[""]`)}},
		{"a padded channel role", "channel_roles", []string{grantEntry("a", "1", `"channel_roles":[" ops"]`)}},
		{"a padded repository", "repository", []string{grantEntry("a", "1", `"handles":[{"handle":"h","repository":"r "}]`)}},
		{"an unknown field in a pair", "unknown field", []string{grantEntry("a", "1", `"handles":[{"handle":"h","repo":"r"}]`)}},
		{"a field twice in a pair", "appears twice", []string{grantEntry("a", "1", `"handles":[{"handle":"h","handle":"i"}]`)}},
		{"a field twice after a list", "appears twice", []string{grantEntry("a", "1", `"capabilities":["c"],"Capabilities":["d"]`)}},
	}
	for _, c := range refused {
		_, err := ParseKeyStore([]byte("[" + strings.Join(c.entries, ",") + "]"))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error about %q", c.name, err, c.want)
		}
	}
}

// WO-418@v2: what the file grants is on the entry the server looks a token up to.
func TestTokenFileGrantsAreKept(t *testing.T) {
	keys, err := ParseKeyStore([]byte("[" + grantEntry("a", "1",
		`"handles":[{"handle":"h","repository":"r"}],"channel_roles":["ops"],"capabilities":["c"]`) + "]"))
	if err != nil {
		t.Fatal(err)
	}
	entry := keys.Lookup("1")
	if entry == nil || len(entry.Handles) != 1 || entry.Handles[0] != (HandleGrant{Handle: "h", Repository: "r"}) ||
		!slices.Equal(entry.ChannelRoles, []string{"ops"}) || !slices.Equal(entry.Capabilities, []string{"c"}) {
		t.Errorf("entry = %+v", entry)
	}
}
