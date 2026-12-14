// A bounded, isolated smoke test for the upstream browser shutdown fix.
// Run only inside a disposable Docker container with no network and no real account state.
package main

import (
    "fmt"
    "os"
    "path/filepath"
    "strconv"
    "strings"
    "time"

    "github.com/xpzouying/xiaohongshu-mcp/browser"
)

type chromeProcess struct {
    pid     int
    profile string
}

func runningChrome() []chromeProcess {
    entries, err := os.ReadDir("/proc")
    if err != nil { panic(err) }
    var found []chromeProcess
    for _, entry := range entries {
        pid, err := strconv.Atoi(entry.Name())
        if err != nil { continue }
        cmdline, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
        if err != nil { continue }
        cmd := strings.ReplaceAll(string(cmdline), "\x00", " ")
        if !strings.Contains(cmd, "/app/cache/") || !strings.Contains(cmd, "chrome") { continue }
        p := chromeProcess{pid: pid}
        for _, arg := range strings.Split(string(cmdline), "\x00") {
            if strings.HasPrefix(arg, "--user-data-dir=") {
                p.profile = strings.TrimPrefix(arg, "--user-data-dir=")
            }
        }
        found = append(found, p)
    }
    return found
}

func processAlive(pid int) bool {
    state, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
    if os.IsNotExist(err) { return false }
    if err != nil { return true }
    for _, line := range strings.Split(string(state), "\n") {
        if strings.HasPrefix(line, "State:") {
            return !strings.Contains(line, "Z (zombie)") && !strings.Contains(line, "X (dead)")
        }
    }
    return true
}

func run(mode string) error {
    if mode != "normal" && mode != "stuck" { return fmt.Errorf("invalid mode %q", mode) }
    isolated, err := os.MkdirTemp("", "xhs-browser-close-smoke-")
    if err != nil { return err }
    defer os.RemoveAll(isolated)
    for key, value := range map[string]string{
        "HOME": filepath.Join(isolated, "home"),
        "XDG_CONFIG_HOME": filepath.Join(isolated, "config"),
        "COOKIES_PATH": filepath.Join(isolated, "cookies.json"),
    } {
        if err := os.Setenv(key, value); err != nil { return err }
    }

    b := browser.NewBrowser(true)
    page := b.NewPage()
    if err := page.Navigate("about:blank"); err != nil { return fmt.Errorf("navigate: %w", err) }
    if mode == "stuck" {
        // Force a renderer busy loop with synthetic local JS. Never contact XHS.
        go func() { _, _ = page.Eval("() => { for (;;) {} }") }()
        time.Sleep(350 * time.Millisecond)
    }

    before := runningChrome()
    if len(before) == 0 { return fmt.Errorf("no launched Chrome process observed") }
    profiles := make(map[string]struct{})
    for _, child := range before {
        if child.profile != "" { profiles[child.profile] = struct{}{} }
    }
    closed := make(chan error, 1)
    start := time.Now()
    go func() {
        defer func() {
            if p := recover(); p != nil { closed <- fmt.Errorf("browser close panic: %v", p) }
        }()
        b.Close() // Deliberately no page.Close: upstream #933 regression scenario.
        closed <- nil
    }()
    select {
    case err := <-closed:
        if err != nil { return err }
    case <-time.After(25 * time.Second):
        return fmt.Errorf("browser.Close blocked beyond 25s (%s), watchdog cleanup is not a pass", mode)
    }

    deadline := time.Now().Add(8 * time.Second)
    for {
        live := []int{}
        for _, child := range before {
            if processAlive(child.pid) { live = append(live, child.pid) }
        }
        profilesLeft := []string{}
        for dir := range profiles {
            if _, err := os.Stat(dir); err == nil { profilesLeft = append(profilesLeft, dir) }
        }
        if len(live) == 0 && len(profilesLeft) == 0 {
            fmt.Printf("PASS %s: close=%s chrome_before=%d chrome_alive=0 profile_left=0\n",
                mode, time.Since(start).Truncate(time.Millisecond), len(before))
            return nil
        }
        if time.Now().After(deadline) {
            return fmt.Errorf("close returned but cleanup incomplete (%s): live_chrome=%v profiles=%v", mode, live, profilesLeft)
        }
        time.Sleep(200 * time.Millisecond)
    }
}

func main() {
    if len(os.Args) != 2 { fmt.Fprintln(os.Stderr, "usage: browser-close-smoke normal|stuck"); os.Exit(2) }
    if err := run(os.Args[1]); err != nil { fmt.Fprintln(os.Stderr, "FAIL:", err); os.Exit(1) }
}
