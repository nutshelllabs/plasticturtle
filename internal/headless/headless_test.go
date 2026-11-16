package headless

import (
	"bufio"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestContractDocCodeTableMatchesCodes(t *testing.T) {
	f, err := os.Open("../../doc/headless-contract.md")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	row := regexp.MustCompile("^\\| `([a-z_]+)` \\|")
	var doc []string
	inTable := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "## ") {
			inTable = line == "## Error codes"
			continue
		}
		if m := row.FindStringSubmatch(line); inTable && m != nil {
			doc = append(doc, m[1])
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}

	var code []string
	for _, c := range Codes() {
		code = append(code, string(c))
	}
	if strings.Join(doc, " ") != strings.Join(code, " ") {
		t.Errorf("doc/headless-contract.md code table\n  %v\ndiffers from headless.Codes()\n  %v", doc, code)
	}
}

func TestParseConfig(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/file"
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	good := []string{
		`{"image":"base","network":{"policy":"open"}}`,
		`{"image":"ghcr.io/x/y:1","cpu":2,"memory":4096,"network":{"policy":"restricted","allow":["GitHub.com.","*.Example.com"]},"mounts":[{"name":"src","host_path":"` + dir + `","read_only":true}]}`,
		`{"image":"base","network":{"policy":"restricted"}}`,
		`{"image":"base","network":{"policy":"open"},"reverse_ports":[{"vm_port":1024,"host_port":1},{"vm_port":65535,"host_port":65535},{"vm_port":2000,"host_port":1}]}`,
	}
	for _, in := range good {
		if _, err := ParseConfig(strings.NewReader(in), true); err != nil {
			t.Errorf("ParseConfig(%s): %v", in, err)
		}
	}

	bad := []string{
		``,
		`null`,
		`[]`,
		`{"image":"base"}`, // network is required
		`{"network":{"policy":"open"}}`,
		`{"image":"base","network":{"policy":"open"},"ports":[]}`,
		`{"image":"base","network":{"policy":"open"}} {}`,
		`{"image":"base","network":{"policy":"open","allow":["github.com"]}}`,
		`{"image":"base","network":{"policy":"closed"}}`,
		`{"image":"base","network":{"policy":"restricted","allow":["https://github.com"]}}`,
		`{"image":"base","network":{"policy":"restricted","allow":["github.com","GitHub.com"]}}`,
		`{"image":"base","cpu":0,"network":{"policy":"open"}}`,
		`{"image":"base","memory":256,"network":{"policy":"open"}}`,
		`{"image":"base","network":{"policy":"open"},"mounts":[{"name":"a b","host_path":"` + dir + `"}]}`,
		`{"image":"base","network":{"policy":"open"},"mounts":[{"name":"a","host_path":"relative"}]}`,
		`{"image":"base","network":{"policy":"open"},"mounts":[{"name":"a","host_path":"` + dir + `/missing"}]}`,
		`{"image":"base","network":{"policy":"open"},"mounts":[{"name":"a","host_path":"` + file + `"}]}`,
		`{"image":"base","network":{"policy":"open"},"mounts":[{"name":"a","host_path":"` + dir + `"},{"name":"a","host_path":"` + dir + `"}]}`,
		`{"image":"base","network":{"policy":"open"},"reverse_ports":[{"vm_port":1023,"host_port":80}]}`,  // privileged guest port
		`{"image":"base","network":{"policy":"open"},"reverse_ports":[{"vm_port":65536,"host_port":80}]}`, // out of range
		`{"image":"base","network":{"policy":"open"},"reverse_ports":[{"host_port":80}]}`,                 // vm_port missing
		`{"image":"base","network":{"policy":"open"},"reverse_ports":[{"vm_port":2000,"host_port":0}]}`,
		`{"image":"base","network":{"policy":"open"},"reverse_ports":[{"vm_port":2000,"host_port":65536}]}`,
		`{"image":"base","network":{"policy":"open"},"reverse_ports":[{"vm_port":2000,"host_port":1},{"vm_port":2000,"host_port":2}]}`,
		`{"image":"base","network":{"policy":"open"},"reverse_ports":[{"vm_port":2000,"host_port":1,"host":"0.0.0.0"}]}`,
	}
	for _, in := range bad {
		_, err := ParseConfig(strings.NewReader(in), true)
		if CodeOf(err) != CodeInvalidConfig {
			t.Errorf("ParseConfig(%s) = %v, want invalid_config", in, err)
		}
	}

	c, err := ParseConfig(strings.NewReader(`{"network":{"policy":"restricted","allow":["GitHub.com.","*.Example.com"]}}`), false)
	if err != nil {
		t.Fatalf("start config without image: %v", err)
	}
	if got := strings.Join(c.Network.Allow, ","); got != "github.com,*.example.com" || c.Mounts == nil || c.ReversePorts == nil {
		t.Errorf("normalized = %+v, want lowercased domains and non-nil mounts and reverse_ports", c)
	}

	_, err = ParseConfig(strings.NewReader(`{"image":"base","network":{"policy":"open"},"reverse_ports":[{"vm_port":22,"host_port":80}]}`), true)
	if err == nil || !strings.Contains(err.Error(), "privileged") {
		t.Errorf("privileged vm_port error = %v, want it to say why", err)
	}
}

func TestValidateKey(t *testing.T) {
	for _, k := range []string{"a", "elf/owner-1", strings.Repeat("é", 128), "has space"} {
		if err := ValidateKey(k); err != nil {
			t.Errorf("ValidateKey(%q): %v", k, err)
		}
	}
	for _, k := range []string{"", strings.Repeat("a", 257), "bad\xff", "tab\there", "nl\n", "del\x7f"} {
		if CodeOf(ValidateKey(k)) != CodeInvalidArgument {
			t.Errorf("ValidateKey(%q) accepted", k)
		}
	}
}
