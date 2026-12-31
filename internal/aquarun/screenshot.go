package aquarun

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type ScreenshotReceipt struct {
	OK           bool   `json:"ok"`
	User         string `json:"user,omitempty"`
	Path         string `json:"path,omitempty"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	Bytes        int    `json:"bytes,omitempty"`
	Display      string `json:"display,omitempty"`
	DisplayCount int    `json:"display_count,omitempty"`
	Error        string `json:"error,omitempty"`
}

var (
	screenshotGOOS           = func() string { return runtime.GOOS }
	screenshotHasKeychainFn  = HasOffscreenKeychainPassword
	screenshotReadKeychainFn = ReadOffscreenKeychainPassword
	screenshotCaptureFn      = CaptureHeadlessRFBScreenshot
	screenshotNowFn          = time.Now
)

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".aquarun-screenshot-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func emitScreenshotReceipt(asJSON bool, rec ScreenshotReceipt, rc int) int {
	if asJSON {
		raw, _ := json.MarshalIndent(rec, "", "  ")
		fmt.Println(string(raw))
		return rc
	}
	if !rec.OK {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %s\n", rec.Error)
		return rc
	}
	fmt.Printf("[aquarun] Saved screenshot (%dx%d, display=%s, %d bytes): %s\n", rec.Width, rec.Height, rec.Display, rec.Bytes, rec.Path)
	return rc
}

func RunScreenshot(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	cfg := LoadConfig(cfgPath)

	fs := flag.NewFlagSet("aquarun screenshot", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: aquarun screenshot [flags] [output.png]")
		fmt.Fprintln(os.Stderr, "Capture a zero-TCC PNG screenshot of the offscreen Aqua desktop via encrypted loopback RFB.")
		fmt.Fprintln(os.Stderr, "\nFlags:")
		fs.PrintDefaults()
	}
	var (
		_           = fs.String("config", cfgPath, "Config file path")
		flagUser    = fs.String("user", envOr("AQUARUN_USER", cfg.User), "Secondary macOS username")
		flagOutput  = fs.String("output", "", "Output PNG file path")
		flagOut     = fs.String("o", "", "Shorthand for --output")
		flagDisplay = fs.String("display", "main", "Display to capture: main, all, or 1-based index")
		flagTimeout = fs.Int("timeout", 15, "Capture timeout in seconds")
		flagJSON    = fs.Bool("json", false, "Output machine-readable JSON")
	)
	args, err := parseRunnerFlags(fs, argv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if screenshotGOOS() != "darwin" {
		return emitScreenshotReceipt(*flagJSON, ScreenshotReceipt{OK: false, Error: "aquarun screenshot requires macOS"}, 2)
	}

	user := strings.TrimSpace(*flagUser)
	if err := ValidateUsername(user); err != nil {
		return emitScreenshotReceipt(*flagJSON, ScreenshotReceipt{OK: false, Error: err.Error()}, 2)
	}
	if err := validateRFBDisplaySelector(*flagDisplay); err != nil {
		return emitScreenshotReceipt(*flagJSON, ScreenshotReceipt{OK: false, User: user, Error: err.Error()}, 2)
	}

	outPath := strings.TrimSpace(*flagOutput)
	if outPath == "" {
		outPath = strings.TrimSpace(*flagOut)
	}
	if len(args) > 1 {
		return emitScreenshotReceipt(*flagJSON, ScreenshotReceipt{OK: false, User: user, Error: "expected at most one output file path"}, 2)
	}
	if len(args) == 1 {
		if outPath != "" {
			return emitScreenshotReceipt(*flagJSON, ScreenshotReceipt{OK: false, User: user, Error: "specify output path either via --output/-o or positional argument, not both"}, 2)
		}
		outPath = strings.TrimSpace(args[0])
	}
	if outPath == "" {
		outPath = fmt.Sprintf("aquarun-screenshot-%s.png", screenshotNowFn().Format("20060102-150405"))
	}
	outPath = ExpandHome(outPath)

	if !screenshotHasKeychainFn(user) {
		return emitScreenshotReceipt(*flagJSON, ScreenshotReceipt{
			OK:    false,
			User:  user,
			Error: fmt.Sprintf("no headless credentials stored for %q; run 'aquarun connect --save-keychain' first", user),
		}, 2)
	}
	password, err := screenshotReadKeychainFn(user)
	if err != nil {
		return emitScreenshotReceipt(*flagJSON, ScreenshotReceipt{
			OK:    false,
			User:  user,
			Error: fmt.Sprintf("read headless credentials for %q: %v", user, err),
		}, 1)
	}

	timeoutSec := *flagTimeout
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	defer cancel()

	res, err := screenshotCaptureFn(ctx, RFBScreenshotOptions{
		Addr:     DefaultHeadlessRFBAddr,
		User:     user,
		Password: password,
		Display:  strings.TrimSpace(*flagDisplay),
	})
	if err != nil {
		return emitScreenshotReceipt(*flagJSON, ScreenshotReceipt{
			OK:    false,
			User:  user,
			Error: fmt.Sprintf("capture offscreen screenshot: %v", err),
		}, 1)
	}

	if err := writeFileAtomic(outPath, res.PNG, 0o644); err != nil {
		return emitScreenshotReceipt(*flagJSON, ScreenshotReceipt{
			OK:    false,
			User:  user,
			Error: fmt.Sprintf("write screenshot %s: %v", outPath, err),
		}, 1)
	}
	absPath, absErr := filepath.Abs(outPath)
	if absErr == nil {
		outPath = absPath
	}
	return emitScreenshotReceipt(*flagJSON, ScreenshotReceipt{
		OK:           true,
		User:         user,
		Path:         outPath,
		Width:        res.Width,
		Height:       res.Height,
		Bytes:        len(res.PNG),
		Display:      res.Display,
		DisplayCount: res.DisplayCount,
	}, 0)
}
