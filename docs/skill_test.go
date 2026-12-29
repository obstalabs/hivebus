package docs

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// WO-476: the address the guide tells agents to use, replaced by a free one in the test
const guideAddress = "127.0.0.1:7081"

// WO-476: how long one command of the guide may take
const guideCommandLimit = 90 * time.Second

var fencedBlock = regexp.MustCompile("(?ms)^```([a-z]*)\n(.*?)^```\n")

// WO-476: the fenced blocks of the guide, by language; an unmatched or unknown fence fails the test
func guideBlocks(t *testing.T) map[string][]string {
	t.Helper()
	found := fencedBlock.FindAllStringSubmatch(Skill, -1)
	if fences := len(regexp.MustCompile("(?m)^```").FindAllString(Skill, -1)); fences != 2*len(found) {
		t.Fatalf("the guide has %d fence lines for %d blocks", fences, len(found))
	}
	blocks := map[string][]string{}
	for _, block := range found {
		if block[1] != "sh" && block[1] != "json" && block[1] != "toml" {
			t.Fatalf("fence language %q: commands must be in sh blocks, so that they are run", block[1])
		}
		blocks[block[1]] = append(blocks[block[1]], block[2])
	}
	return blocks
}

// WO-476: the value that follows a flag in a command
func flagValue(t *testing.T, command, flag string) string {
	t.Helper()
	fields := strings.Fields(command)
	for i, field := range fields {
		if field == flag && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	t.Fatalf("no %s in %q", flag, command)
	return ""
}

// WO-476: the one block holding a command
func blockWith(t *testing.T, blocks []string, parts ...string) string {
	t.Helper()
	var matched []string
next:
	for _, block := range blocks {
		for _, part := range parts {
			if !strings.Contains(block, part) {
				continue next
			}
		}
		matched = append(matched, block)
	}
	if len(matched) != 1 {
		t.Fatalf("%d blocks hold %v, want 1", len(matched), parts)
	}
	return matched[0]
}

// WO-476: every key of the documented example must exist in what the program printed
func missingKeys(example, real any, path string) []string {
	switch want := example.(type) {
	case map[string]any:
		have, ok := real.(map[string]any)
		if !ok {
			return []string{path}
		}
		var missing []string
		for key, value := range want {
			if _, ok := have[key]; !ok {
				missing = append(missing, path+"."+key)
				continue
			}
			missing = append(missing, missingKeys(value, have[key], path+"."+key)...)
		}
		return missing
	case []any:
		have, ok := real.([]any)
		if !ok || len(have) == 0 {
			return []string{path}
		}
		return missingKeys(want[0], have[0], path+"[0]")
	default:
		return nil
	}
}

// WO-476: every command in the guide runs, in order, against a real server started as the guide says
func TestEveryCommandInTheGuideRuns(t *testing.T) {
	blocks := guideBlocks(t)
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "hivebus"), "../cmd/hivebus")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	_ = free.Close()
	env := []string{"HOME=" + dir, "PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
	run := func(script string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), guideCommandLimit)
		defer cancel()
		command := exec.CommandContext(ctx, "sh", "-eu", "-c", strings.ReplaceAll(script, guideAddress, address))
		command.Env = env
		var stdout, stderr bytes.Buffer
		command.Stdout, command.Stderr = &stdout, &stderr
		if err := command.Run(); err != nil {
			t.Fatalf("%q: %v\n%s%s", script, err, stdout.String(), stderr.String())
		}
		return stdout.String()
	}

	serve := blockWith(t, blocks["sh"], "hivebus serve")
	server := exec.Command("sh", "-c", "exec "+strings.ReplaceAll(serve, guideAddress, address))
	server.Env = env
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		response, err := http.Get("http://" + address + "/healthz")
		if err == nil {
			_ = response.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server the guide starts did not answer: %v", err)
		}
	}

	join := blockWith(t, blocks["sh"], "hivebus listen", "--participant") // WO-519@v1: only the join names it so
	say := blockWith(t, blocks["sh"], "hivebus say", "Answer with the number")
	heredoc := blockWith(t, blocks["sh"], "hivebus say", "<<") // WO-516@v1
	wait := blockWith(t, blocks["sh"], "hivebus listen", "--ack")
	inbox := blockWith(t, blocks["sh"], "hivebus inbox")
	version := blockWith(t, blocks["sh"], "hivebus version")
	if len(blocks["sh"]) != 7 { // WO-516@v1: the heredoc example is run too
		t.Fatalf("the guide has %d command blocks; this test runs 7 kinds", len(blocks["sh"]))
	}
	// WO-516@v1: the guide quotes its names, and the peer is named without the quotes
	me := strings.Trim(flagValue(t, join, "--participant"), "'")
	peer := strings.Trim(flagValue(t, say, "--to"), "'")
	peerJoins := "hivebus listen --server http://" + guideAddress + " --insecure --session-id peer-session" +
		" --participant " + peer + " --timeout 0s --ack"
	peerSays := func(text string) {
		run("hivebus say --server http://" + guideAddress + " --insecure --session-id peer-session --from " +
			peer + " --to " + me + " '" + text + "'")
	}

	run(version)
	if out := run(join); !strings.Contains(out, `"status": "timeout"`) {
		t.Fatalf("join printed %s", out)
	}
	if out := run(say); !strings.Contains(out, `"status": "queued"`) {
		t.Fatalf("say printed %s", out)
	}
	if out := run(peerJoins); !strings.Contains(out, "What is 17 plus 25?") {
		t.Fatalf("the peer did not get the question: %s", out)
	}
	peerSays("42")
	answered := run(wait)
	if !strings.Contains(answered, `"status": "message"`) || !strings.Contains(answered, `"body": "42"`) {
		t.Fatalf("waiting printed %s", answered)
	}
	peerSays("one more")
	if out := run(inbox); !strings.Contains(out, `"body": "one more"`) {
		t.Fatalf("inbox printed %s", out)
	}

	var documented, printed map[string]any
	if err := json.Unmarshal([]byte(blockWith(t, blocks["json"], `"status": "message"`)), &documented); err != nil {
		t.Fatalf("the example output is not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(answered), &printed); err != nil {
		t.Fatal(err)
	}
	if missing := missingKeys(documented, printed, "output"); len(missing) > 0 {
		t.Errorf("the example shows keys the program does not print: %v", missing)
	}
	for _, block := range blocks["json"] {
		if !json.Valid([]byte(block)) {
			t.Errorf("not valid JSON:\n%s", block)
		}
	}
	checkGuideHeredoc(t, run, dir, heredoc, peer) // WO-516@v1
}
