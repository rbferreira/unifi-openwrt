// SPDX-License-Identifier: GPL-2.0-or-later

package openwrt

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// upHarness runs contrib/airport/up.sh itself against stand-ins for the unit's
// commands. Files in the state directory say what the unit sees: "assoc" (the
// uplink is associated), "gw" (the gateway answers a ping).
type upHarness struct {
	t   *testing.T
	dir string
}

func startUp(t *testing.T, state ...string) *upHarness {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX system")
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep")
	}
	src, err := os.ReadFile("../../contrib/airport/up.sh")
	if err != nil {
		t.Fatal(err)
	}
	h := &upHarness{t, t.TempDir()}
	for _, d := range []string{"bin", "flash", "mem/uowap", "s"} {
		if err := os.MkdirAll(filepath.Join(h.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s := string(src)
	for _, r := range [][2]string{
		{"PATH=/sbin:/usr/sbin:/bin:/usr/bin", "PATH=" + h.dir + "/bin:$PATH; S=" + h.dir + "/s; export S"},
		{"/mnt/Flash/mesh", h.dir + "/flash"},
		{"/mnt/Memory", h.dir + "/mem"},
		{"/usr/bin/acp", "acp"},
		{"/var/run/ACPd.pid", h.dir + "/s/acpd.pid"},
	} {
		if !strings.Contains(s, r[0]) {
			t.Fatalf("up.sh no longer has %q", r[0])
		}
		s = strings.ReplaceAll(s, r[0], r[1])
	}
	acpd := exec.Command(sleep, "60")
	if err := acpd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { acpd.Process.Kill(); acpd.Wait() })
	for name, body := range map[string]string{
		"bin/ifconfig": `case "$*" in
wlan9) [ -f $S/assoc ] && echo "	status: associated"; echo "	ssid up channel 44 (5220 Mhz)";;
"wlan9 create"*) echo x >> $S/joins;;
esac
exit 0`,
		"bin/brconfig": `case "$*" in
bridge0) [ -f $S/inbr ] && echo "		wlan9 flags=3<LEARNING,DISCOVER>";;
"bridge0 add wlan9 up") : > $S/inbr;;
"bridge0 delete wlan9") rm -f $S/inbr;;
esac
exit 0`,
		"bin/route":            `echo "    gateway: 192.0.2.1"`,
		"bin/ping":             `[ -f $S/gw ]`,
		"bin/ps":               `exit 0`,
		"bin/acp":              `exit 0`, // no link on the WAN port
		"bin/sleep":            `[ "$1" = 5 ] && echo x >> $S/passes; exec ` + sleep + ` 0.01`,
		"flash/wpa_supplicant": `exec ` + sleep + ` 60`,
	} {
		h.write(name, "#!/bin/sh\n"+body+"\n")
	}
	h.write("flash/wpa.conf", "x\n")
	h.write("s/acpd.pid", strconv.Itoa(acpd.Process.Pid))
	h.write("up.sh", s)
	for _, f := range state {
		h.write("s/"+f, "")
	}
	cmd := exec.Command("sh", filepath.Join(h.dir, "up.sh"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if p := strings.TrimSpace(h.read("mem/wpa.pid")); p != "" {
			exec.Command("kill", p).Run()
		}
	})
	return h
}

func (h *upHarness) write(name, body string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, name), []byte(body), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

func (h *upHarness) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(h.dir, name))
	return string(b)
}

func (h *upHarness) has(name string) bool {
	_, err := os.Stat(filepath.Join(h.dir, name))
	return err == nil
}

func (h *upHarness) remove(name string) { os.Remove(filepath.Join(h.dir, name)) }

func (h *upHarness) count(name string) int { return strings.Count(h.read(name), "x") }

func (h *upHarness) until(what string, ok func() bool) {
	h.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	h.t.Fatalf("never happened: %s\n%s", what, h.read("mem/mesh.log"))
}

// passes waits for n more turns of the watch loop.
func (h *upHarness) passes(n int) {
	h.t.Helper()
	end := h.count("s/passes") + n
	h.until("the loop turning", func() bool { return h.count("s/passes") >= end })
}

// wlans puts one WLAN per band on the air, as the daemon does.
func (h *upHarness) wlans() {
	h.write("mem/uowap/wlan11.pid", "")
	h.write("mem/uowap/wlan20.pid", "")
}

func (h *upHarness) onAir() bool {
	return h.has("mem/uowap/wlan11.pid") || h.has("mem/uowap/wlan20.pid")
}

// The uplink stalls: still "associated", but nothing sent gets out.
func TestUpSilentGateway(t *testing.T) {
	h := startUp(t, "assoc", "gw")
	h.until("the first join", func() bool { return h.count("s/joins") == 1 && h.has("s/inbr") })
	h.passes(5)
	h.wlans()
	h.passes(5)
	if !h.onAir() || h.has("mem/isolated") || h.count("s/joins") != 1 {
		t.Fatalf("a healthy uplink was touched:\n%s", h.read("mem/mesh.log"))
	}
	h.remove("s/gw")
	h.until("a second join", func() bool { return h.count("s/joins") >= 2 })
	if h.onAir() || !h.has("mem/isolated") {
		t.Fatalf("WLANs on the air without a network:\n%s", h.read("mem/mesh.log"))
	}
	h.wlans() // the daemon was in the middle of an apply
	h.until("the late WLANs going too", func() bool { return !h.onAir() })
	h.passes(60) // 3, 6, 12, 24 looks between joins, not one every 3
	if n := h.count("s/joins"); n > 6 {
		t.Errorf("%d joins: the wait does not grow", n)
	}
	h.write("s/gw", "")
	h.until("the WLANs being allowed again", func() bool { return !h.has("mem/isolated") })
	n := h.count("s/joins")
	h.wlans()
	h.passes(10)
	if !h.onAir() || h.count("s/joins") != n {
		t.Errorf("not left alone after the gateway came back:\n%s", h.read("mem/mesh.log"))
	}
}

// A gateway that does not answer pings at all is no reason to touch the uplink.
func TestUpGatewayNeverAnswers(t *testing.T) {
	h := startUp(t, "assoc")
	h.until("the join", func() bool { return h.has("s/inbr") })
	h.wlans()
	h.passes(40)
	if h.count("s/joins") != 1 || h.has("mem/isolated") || !h.onAir() {
		t.Errorf("acted on a gateway that never answered:\n%s", h.read("mem/mesh.log"))
	}
}

// No parent in range: no WLANs, and they are allowed again once there is one.
func TestUpNotAssociated(t *testing.T) {
	h := startUp(t, "gw", "assoc")
	h.until("the join", func() bool { return h.has("s/inbr") })
	h.passes(2)
	h.wlans()
	h.remove("s/assoc")
	h.remove("s/gw")
	h.until("the WLANs going", func() bool { return h.has("mem/isolated") && !h.onAir() })
	h.write("s/assoc", "")
	h.write("s/gw", "")
	h.until("the WLANs being allowed again", func() bool { return !h.has("mem/isolated") })
}
