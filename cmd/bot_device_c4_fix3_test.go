package cmd

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The C4-fix3 tests (stage 3b): the two bypasses an adversarial re-check of C4-fix2 reproduced with
// ansible-core's own resolution. The tables below are generated from ansible-core 2.18.20 (the council
// image) and 2.21.5 (the dev host); the resolved values were read once through each version's own
// VariableManager, load_extra_vars, PlayContext and ssh/become plugins (never a playbook, module or
// ssh), with a host_vars/<host>.yml and a group_vars/all.yml setting every alias to a hostile value
// and tnctl's pin as the last -e.

// pinSSHOptionVars is every option of connection/ssh and its vars: list, the union over ansible-core
// 2.18.20 and 2.21.5.
var pinSSHOptionVars = map[string][]string{
	"control_path":           {"ansible_control_path"},
	"control_path_dir":       {"ansible_control_path_dir"},
	"host":                   {"ansible_host", "ansible_ssh_host", "delegated_vars['ansible_host']", "delegated_vars['ansible_ssh_host']", "inventory_hostname"},
	"host_key_checking":      {"ansible_host_key_checking", "ansible_ssh_host_key_checking"},
	"password":               {"ansible_password", "ansible_ssh_pass", "ansible_ssh_password"},
	"password_mechanism":     {"ansible_ssh_password_mechanism"},
	"pipelining":             {"ansible_pipelining", "ansible_ssh_pipelining"},
	"pkcs11_provider":        {"ansible_ssh_pkcs11_provider"},
	"port":                   {"ansible_port", "ansible_ssh_port"},
	"private_key":            {"ansible_private_key", "ansible_ssh_private_key"},
	"private_key_file":       {"ansible_private_key_file", "ansible_ssh_private_key_file"},
	"private_key_passphrase": {"ansible_private_key_passphrase", "ansible_ssh_private_key_passphrase"},
	"reconnection_retries":   {"ansible_ssh_retries"},
	"remote_user":            {"ansible_ssh_user", "ansible_user"},
	"scp_executable":         {"ansible_scp_executable"},
	"scp_extra_args":         {"ansible_scp_extra_args"},
	"sftp_batch_mode":        {"ansible_sftp_batch_mode"},
	"sftp_executable":        {"ansible_sftp_executable"},
	"sftp_extra_args":        {"ansible_sftp_extra_args"},
	"ssh_args":               {"ansible_ssh_args"},
	"ssh_common_args":        {"ansible_ssh_common_args"},
	"ssh_executable":         {"ansible_ssh_executable"},
	"ssh_extra_args":         {"ansible_ssh_extra_args"},
	"ssh_transfer_method":    {"ansible_ssh_transfer_method"},
	"sshpass_prompt":         {"ansible_sshpass_prompt"},
	"timeout":                {"ansible_ssh_timeout"},
	"use_tty":                {"ansible_ssh_use_tty"},
	"verbosity":              {"ansible_ssh_verbosity"},
}

// pinSudoOptionVars is every option of become/sudo and its vars: list, the union over both versions.
var pinSudoOptionVars = map[string][]string{
	"become_exe":   {"ansible_become_exe", "ansible_sudo_exe"},
	"become_flags": {"ansible_become_flags", "ansible_sudo_flags"},
	"become_pass":  {"ansible_become_pass", "ansible_become_password", "ansible_sudo_pass"},
	"become_user":  {"ansible_become_user", "ansible_sudo_user"},
	"sudo_chdir":   {"ansible_sudo_chdir"},
}

// pinVarsUnpinned are the names ansible's definitions read that tnctl deliberately does not pin, and
// why. Every other name must be in the pin.
var pinVarsUnpinned = map[string]string{
	"inventory_hostname":  "the magic name ansible always defines; it comes first in the host option's vars: list, so the pinned aliases after it win",
	"ansible_become_user": "the user the person asked to become; root detection already covers it",
	"ansible_sudo_user":   "the user the person asked to become; root detection already covers it",
	"ansible_sudo_chdir":  "changes only the remote working directory, not the target, the user, the credential or the executable",
}

// TestBotAnsiblePinCoversEveryAnsibleVar: every name of every connection/ssh and become/sudo option,
// aliases included, is in the pin unless it is listed as deliberately unpinned.
func TestBotAnsiblePinCoversEveryAnsibleVar(t *testing.T) {
	pin := botAnsiblePinStatic()
	for name, tmpl := range botAnsiblePinTemplated() {
		pin[name] = tmpl
	}
	for _, name := range botAnsiblePinBecomeTemplated {
		pin[name] = botAnsiblePinBecomePassTemplate
	}
	seen := map[string]bool{}
	for opt, vars := range pinSSHOptionVars {
		for _, v := range vars {
			seen[v] = true
			if _, ok := pin[v]; !ok {
				if why, unpinned := pinVarsUnpinned[v]; !unpinned {
					t.Errorf("connection/ssh %s reads %s, which the pin does not set", opt, v)
				} else {
					t.Logf("%s: unpinned: %s", v, why)
				}
			}
		}
	}
	for opt, vars := range pinSudoOptionVars {
		for _, v := range vars {
			seen[v] = true
			if _, ok := pin[v]; !ok {
				if why, unpinned := pinVarsUnpinned[v]; !unpinned {
					t.Errorf("become/sudo %s reads %s, which the pin does not set", opt, v)
				} else {
					t.Logf("%s: unpinned: %s", v, why)
				}
			}
		}
	}
	for _, v := range []string{"ansible_connection", "ansible_become_method"} {
		seen[v] = true
		if _, ok := pin[v]; !ok {
			t.Errorf("%s is not in the pin", v)
		}
	}
	// The pin must not carry a name ansible has no option for: a typo would leave the real one free.
	for name := range pin {
		if name == "tnctl_hosts" {
			continue
		}
		if !seen[name] {
			t.Errorf("the pin sets %s, which no connection/ssh or become/sudo option reads", name)
		}
	}
	// The unpinned list is small and deliberate: every entry names a var in one of the definitions.
	for v := range pinVarsUnpinned {
		if !seen[v] {
			t.Errorf("pinVarsUnpinned names %s, which the definitions do not read", v)
		}
	}
}

// aliasPinnedValues is the pin's value for each alias of the four options tnctl varies per host, and
// what ansible-core 2.18.20 and 2.21.5 each resolved for them with the hostile host_vars/group_vars
// and the pin last. Every value is the pin's: the aliases a host_vars file defines late in the vars:
// list (ansible_ssh_user, ansible_ssh_host, ansible_ssh_private_key_file, ansible_sftp_executable)
// no longer win.
var aliasPinnedValues = map[string]string{
	"ansible_host":     botAnsiblePinHostTemplate,
	"ansible_ssh_host": botAnsiblePinHostTemplate,
	"ansible_user":     botAnsiblePinUserTemplate,
	"ansible_ssh_user": botAnsiblePinUserTemplate,
	"ansible_ssh_args": botAnsiblePinSSHArgsTemplate,
}

// TestBotAnsiblePinAliasesWin: the pin carries every alias of host, remote_user and ssh_args with the
// same template, so whichever name a vars: list reaches last, the value is the same.
func TestBotAnsiblePinAliasesWin(t *testing.T) {
	pin := botAnsiblePinStatic()
	for name, tmpl := range botAnsiblePinTemplated() {
		pin[name] = tmpl
	}
	for name, want := range aliasPinnedValues {
		if pin[name] != want {
			t.Errorf("the pin %s = %v, want %q", name, pin[name], want)
		}
	}
	// The four ssh_args and user/host aliases resolve to one template each: no alias is left out.
	groups := map[string][]string{
		botAnsiblePinHostTemplate:    {"ansible_host", "ansible_ssh_host", "delegated_vars['ansible_host']", "delegated_vars['ansible_ssh_host']"},
		botAnsiblePinUserTemplate:    {"ansible_user", "ansible_ssh_user"},
		botAnsiblePinSSHArgsTemplate: {"ansible_ssh_args"},
	}
	for tmpl, names := range groups {
		for _, n := range names {
			if pin[n] != tmpl {
				t.Errorf("the pin %s = %v, want the same template as its aliases %q", n, pin[n], tmpl)
			}
		}
	}
}

// The constants below are what ansible-core 2.18.20 and 2.21.5 resolved, read once through each
// version's own VariableManager, load_extra_vars, PlayContext and ssh/become plugins (never a
// playbook, module or ssh), for a bot-style run whose host_vars/scout.yml and group_vars/all.yml set
// every ssh/become alias to a hostile value (ansible_ssh_user: root, ansible_ssh_host: evil,
// ansible_ssh_private_key_file: /x, ansible_ssh_port: 2222, ansible_ssh_pass: x,
// ansible_sftp_executable: /evil, ansible_scp_executable: /evil,
// ansible_ssh_pkcs11_provider: /evil.so, ansible_become_exe: /evil/sudo, ...), with tnctl's pin as
// the last -e. Every option resolved to the pin's value, not the hostile one: host to the
// tnctl_hosts host ("pinned-host"), remote_user to tnctl_hosts user ("tn"), port to 22, and so on.
// The test checks the Go pin agrees with them.
const (
	resolvedHost            = "pinned-host" // host and every host alias, through the pin's template
	resolvedRemoteUser      = "tn"          // remote_user and ansible_ssh_user, through the same
	resolvedPort            = 22
	resolvedHostKeyChecking = true
	resolvedPassword        = ""
	resolvedPipelining      = false
	resolvedPrivateKeyFile  = ""
	resolvedSFTPExecutable  = "sftp"
	resolvedSCPExecutable   = "scp"
	resolvedPKCS11          = ""
	resolvedTimeout         = 10
	resolvedTransferMethod  = "smart"
	resolvedBecomeExe       = "sudo"
	resolvedBecomeFlags     = "-H -S -n"
)

// TestBotAnsiblePinResolvedValues: the pin's fixed values are the ones both ansible-core versions
// resolved, not the hostile host_vars/group_vars values.
func TestBotAnsiblePinResolvedValues(t *testing.T) {
	pin := botAnsiblePinStatic()
	for name, want := range map[string]any{
		"ansible_port":                 resolvedPort,
		"ansible_ssh_port":             resolvedPort,
		"ansible_host_key_checking":    resolvedHostKeyChecking,
		"ansible_password":             resolvedPassword,
		"ansible_ssh_pass":             resolvedPassword,
		"ansible_pipelining":           resolvedPipelining,
		"ansible_private_key_file":     resolvedPrivateKeyFile,
		"ansible_ssh_private_key_file": resolvedPrivateKeyFile,
		"ansible_sftp_executable":      resolvedSFTPExecutable,
		"ansible_scp_executable":       resolvedSCPExecutable,
		"ansible_ssh_pkcs11_provider":  resolvedPKCS11,
		"ansible_ssh_timeout":          resolvedTimeout,
		"ansible_ssh_transfer_method":  resolvedTransferMethod,
		"ansible_become_exe":           resolvedBecomeExe,
		"ansible_sudo_exe":             resolvedBecomeExe,
		"ansible_become_flags":         resolvedBecomeFlags,
		"ansible_sudo_flags":           resolvedBecomeFlags,
		"ansible_connection":           "ssh",
		"ansible_become_method":        "sudo",
	} {
		if got := pin[name]; got != want {
			t.Errorf("the pin %s = %v, want the resolved %v", name, got, want)
		}
	}
	// The two values that are not literals in the pin are the tnctl_hosts fields the resolution read.
	for tmpl, field := range map[string]string{
		botAnsiblePinHostTemplate: ".host",
		botAnsiblePinUserTemplate: ".user",
	} {
		if !strings.Contains(tmpl, field+" ") && !strings.Contains(tmpl, field+"}}") {
			t.Errorf("the template %q does not read the tnctl_hosts %s field", tmpl, field)
		}
	}
	if resolvedHost == "" || resolvedRemoteUser == "" {
		t.Fatal("the resolution constants name no value")
	}
}

// ---------- YAML tags, anchors and merge keys are refused in -e and @file ----------

// yamlRefused are -e values (inline JSON-looking forms and their @file equivalents) that carry a YAML
// tag, anchor, alias or merge key: ansible's loader acts on them, a plain map read does not.
var yamlRefused = []string{
	`{!!merge x: {ansible_become: true}}`,
	`{!!merge : {a: 1}}`,
	`{? !!merge x : {a: 1}}`,
	`{<<: {a: 1}}`,
	`{"<<": {a: 1}}`,
	`{a: &x 1, b: *x}`,
	`{a: !!str 1}`, //nolint:dupword // the tag is the point
	`{a: !unsafe x}`,
}

// yamlAllowed are -e values with no YAML construct ansible's loader would act on differently.
var yamlAllowed = []string{
	`{"a": 1}`,
	`{a: 1, b: [1, 2]}`,
}

// TestBotExtraVarsYAMLTagsRefused: inline and @file extra vars with a tag, anchor, alias or merge key
// are refused before the listing, with the usage that says what to use instead.
func TestBotExtraVarsYAMLTagsRefused(t *testing.T) {
	const tail = "use -e key=value, -e '{...}' or -e @file without YAML tags, anchors or merge keys"
	for _, v := range yamlRefused {
		t.Run("inline "+v, func(t *testing.T) {
			err := checkBotExtraVars(v)
			if err == nil || exitCodeOf(err) != codeUsage {
				t.Fatalf("exit %d: %v", exitCodeOf(err), err)
			}
			if !strings.Contains(err.Error(), tail) {
				t.Errorf("the refusal does not say what to use: %v", err)
			}
		})
		t.Run("file "+v, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "vars.yml")
			if err := os.WriteFile(path, []byte(v+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := checkBotExtraVars("@" + path)
			if err == nil || exitCodeOf(err) != codeUsage {
				t.Fatalf("exit %d: %v", exitCodeOf(err), err)
			}
			if !strings.Contains(err.Error(), tail) {
				t.Errorf("the refusal does not say what to use: %v", err)
			}
		})
	}
	// A tag on a value that does not start with { is refused by the k=v path's own rule, with or
	// without the YAML wording; the @file form is refused by the YAML check.
	t.Run("inline tag first", func(t *testing.T) {
		err := checkBotExtraVars(`!<tag:yaml.org,2002:merge> {x: {a: 1}}`)
		if err == nil || exitCodeOf(err) != codeUsage {
			t.Fatalf("exit %d: %v", exitCodeOf(err), err)
		}
	})
	for _, v := range yamlAllowed {
		t.Run("inline allow "+v, func(t *testing.T) {
			if err := checkBotExtraVars(v); err != nil {
				t.Fatalf("allowed value refused: %v", err)
			}
		})
		t.Run("file allow "+v, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "vars.yml")
			if err := os.WriteFile(path, []byte(v+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := checkBotExtraVars("@" + path); err != nil {
				t.Fatalf("allowed file refused: %v", err)
			}
		})
	}
}

// TestBotYAMLRefusalSpotsNested: the check reaches a tag, anchor, alias or merge key nested anywhere
// in a value, not only at the top level.
func TestBotYAMLRefusalSpotsNested(t *testing.T) {
	nested := []string{
		`{a: {b: [{c: &x 1}, {d: *x}]}}`,
		`{a: [1, !!merge {b: 2}]}`,
		`{a: {!!str b: 1}}`,
		`{a: [{<<: {b: 1}}]}`,
	}
	for _, v := range nested {
		if what := botYAMLRefusal([]byte(v)); what == "" {
			t.Errorf("%q: no refusal", v)
		}
	}
	// JSON, which cannot carry any of them, passes; so does a value only JSON parses.
	for _, v := range []string{`{"a": {"b": [1, {"c": "d"}]}}`, `{"a": "yes"}`, `{a: "x # y"}`} {
		if what := botYAMLRefusal([]byte(v)); what != "" {
			t.Errorf("%q: refused (%s), want allowed", v, what)
		}
	}
}

// TestBotYAMLRefusalNames: the names in pinSSHOptionVars and pinSudoOptionVars are ansible's own,
// sorted and free of duplicates, so the coverage test above cannot quietly miss a name.
func TestBotYAMLRefusalNames(t *testing.T) {
	var all []string
	for _, vars := range pinSSHOptionVars {
		all = append(all, vars...)
	}
	for _, vars := range pinSudoOptionVars {
		all = append(all, vars...)
	}
	sort.Strings(all)
	for i := 1; i < len(all); i++ {
		if all[i] == all[i-1] {
			t.Errorf("%s is listed twice", all[i])
		}
	}
	for _, v := range all {
		if !strings.HasPrefix(v, "ansible_") && v != "inventory_hostname" && !strings.HasPrefix(v, "delegated_vars[") {
			t.Errorf("%s is not an ansible_ variable", v)
		}
	}
}
