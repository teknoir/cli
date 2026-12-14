package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/teknoir/cli/pkg/desktop"
	"github.com/teknoir/cli/pkg/redact"
)

func init() {
	rootCmd.AddCommand(newDesktopCmd())
}

func defaultDeskSocket() string {
	if s := strings.TrimSpace(os.Getenv("DESKTOP_DESK_SOCKET")); s != "" {
		return s
	}
	return desktop.DefaultSocketPath
}

func defaultPrivacyFile() string {
	if s := strings.TrimSpace(os.Getenv("DESKTOP_PRIVACY_FILE")); s != "" {
		return s
	}
	return desktop.DefaultPrivacyFile
}

// inProcessRoundTripper dispatches HTTP requests directly to an http.Handler in memory
// without opening any TCP port or socket (Blocker 1 fix for direct-mode CLI).
type inProcessRoundTripper struct {
	handler http.Handler
}

func (rt inProcessRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.handler.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

// openDesktopClient returns a desktop.Client backed by the live desk-agent socket when
// present, or an in-memory desk-agent handler over direct X11 otherwise (zero TCP ports,
// and /v1/exec disabled).
func openDesktopClient(sockPath, display, xauth string) (*desktop.Client, func(), error) {
	if sock := strings.TrimSpace(sockPath); sock != "" && desktop.SocketExists(sock) {
		return desktop.NewClient(sock), func() {}, nil
	}
	b, err := desktop.NewX11Backend(desktop.X11Config{
		Display: display,
		XAuth:   xauth,
		Version: Version,
	})
	if err != nil {
		return nil, nil, err
	}
	srv, err := desktop.NewServer(desktop.ServerConfig{
		Backend:     b,
		Display:     display,
		XAuth:       xauth,
		StatusFile:  "",
		PrivacyFile: defaultPrivacyFile(),
		DisableExec: true,
		Redact:      redact.Text,
	})
	if err != nil {
		_ = b.Close()
		return nil, nil, err
	}
	client := &desktop.Client{
		BaseURL:    "http://desktop.inproc",
		HTTPClient: &http.Client{Transport: inProcessRoundTripper{handler: srv.Handler()}},
	}
	cleanup := func() {
		_ = srv.Shutdown(context.Background())
		_ = b.Close()
	}
	return client, cleanup, nil
}

func boolPtr(v bool) *bool { return &v }

// cliSkipYield returns true for interactive human invocations outside council turns so
// typing `tnctl desktop click` in the desktop terminal is not blocked by the user's own Enter key.
func cliSkipYield() bool { return !inCouncilTurn() }

func newDesktopCmd() *cobra.Command {
	var sockPath string
	var display string
	var xauth string

	cmd := &cobra.Command{
		Use:   "desktop",
		Short: "Inspect and control the local X11 desktop and browser",
		Long: `Inspect and control the shared X11 desktop (windows, screenshots, clicks, typing,
clipboard, Chromium CDP, and privacy pause). Uses the local desk-agent Unix socket
when running, or connects to the X11 display directly.`,
	}
	cmd.PersistentFlags().StringVar(&sockPath, "socket", defaultDeskSocket(), "desk-agent Unix domain socket path")
	cmd.PersistentFlags().StringVar(&display, "display", "", "X11 display (default $DISPLAY)")
	cmd.PersistentFlags().StringVar(&xauth, "xauth", "", "Xauthority file path (default $XAUTHORITY)")

	getClient := func() (*desktop.Client, func(), error) {
		return openDesktopClient(sockPath, display, xauth)
	}

	cmd.AddCommand(
		newDesktopServeCmd(&sockPath, &display, &xauth),
		newDesktopInfoCmd(getClient),
		newDesktopActivityCmd(getClient),
		newDesktopWindowsCmd(getClient),
		newDesktopScreenshotCmd(getClient),
		newDesktopPeekCmd(getClient),
		newDesktopClickCmd(getClient),
		newDesktopTypeCmd(getClient),
		newDesktopKeyCmd(getClient),
		newDesktopScrollCmd(getClient),
		newDesktopDragCmd(getClient),
		newDesktopWindowCmd(getClient),
		newDesktopOpenCmd(getClient),
		newDesktopClipboardCmd(getClient),
		newDesktopBrowserCmd(),
		newDesktopPrivacyCmd(),
	)
	return cmd
}

func newDesktopServeCmd(sockPath, display, xauth *string) *cobra.Command {
	var statusFile string
	var privacyFile string

	cmd := &cobra.Command{
		Use:          "serve",
		Short:        "Run the shared-desktop HTTP-over-UDS agent",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if inCouncilTurn() {
				return newErr(codeUsage, "%q is not from inside a council turn: it manages this bot, and it is the person's step.", "tnctl desktop serve")
			}
			ctx, stop := signalContext(cmd.Context())
			defer stop()

			logf := func(format string, args ...any) {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "desktop: "+format+"\n", args...)
			}
			b, err := desktop.NewX11Backend(desktop.X11Config{
				Display:        *display,
				XAuth:          *xauth,
				Version:        Version,
				EagerComposite: true,
				Logf:           logf,
			})
			if err != nil {
				return err
			}
			defer func() { _ = b.Close() }()

			srv, err := desktop.NewServer(desktop.ServerConfig{
				Backend:     b,
				Display:     *display,
				XAuth:       *xauth,
				StatusFile:  statusFile,
				PrivacyFile: privacyFile,
				Redact:      redact.Text,
				Logf:        logf,
			})
			if err != nil {
				return err
			}
			ln, err := desktop.ListenUnix(*sockPath)
			if err != nil {
				return err
			}
			defer func() { _ = os.Remove(*sockPath) }()
			logf("listening on %s", *sockPath)

			errCh := make(chan error, 1)
			go func() { errCh <- srv.Serve(ln) }()

			select {
			case <-ctx.Done():
				shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutCtx)
				return nil
			case err := <-errCh:
				return err
			}
		},
	}
	cmd.Flags().StringVar(&statusFile, "status-file", desktop.DefaultStatusFile, "status JSON file for noVNC")
	cmd.Flags().StringVar(&privacyFile, "privacy-file", defaultPrivacyFile(), "privacy pause marker file")
	return cmd
}

func newDesktopInfoCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:          "info",
		Short:        "Show display geometry and desk-agent capabilities",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()
			info, err := c.Info(cmd.Context())
			if err != nil {
				return err
			}
			if outputFlag == "json" {
				return writeIndentedJSON(cmd.OutOrStdout(), info)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Display %s: %dx%dx%d (scale %.3f -> %dx%d), workspaces %d (current %d), composite=%v, xi2=%v\n",
				info.Display, info.Width, info.Height, info.Depth, info.Scale, info.ScaledWidth, info.ScaledHeight,
				info.Workspaces, info.CurrentWorkspace, info.Composite, info.XI2)
			return nil
		},
	}
	return cmd
}

func newDesktopActivityCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:          "activity",
		Short:        "Show current co-presence, yield cooldown, and privacy pause state",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()
			act, err := c.Activity(cmd.Context())
			if err != nil {
				return err
			}
			if outputFlag == "json" {
				return writeIndentedJSON(cmd.OutOrStdout(), act)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "acting=%v paused=%v yield=%v cooldown_ms=%d last_human=%s\n",
				act.Acting, act.Paused, act.YieldActive, act.CooldownRemainingMs, act.LastHumanInput)
			return nil
		},
	}
	return cmd
}

func newDesktopWindowsCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:          "windows",
		Short:        "List open windows on the desktop",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()
			wins, err := c.Windows(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON || outputFlag == "json" {
				return writeIndentedJSON(cmd.OutOrStdout(), wins)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "ID\tWS\tSTATE\tRECT\tCLASS\tTITLE")
			for _, w := range wins {
				var flags []string
				if w.Focused {
					flags = append(flags, "focused")
				}
				if w.Minimized {
					flags = append(flags, "min")
				}
				if w.Maximized {
					flags = append(flags, "max")
				}
				if w.Fullscreen {
					flags = append(flags, "full")
				}
				state := "-"
				if len(flags) > 0 {
					state = strings.Join(flags, ",")
				}
				_, _ = fmt.Fprintf(tw, "0x%x\t%d\t%s\t%dx%d+%d+%d\t%s\t%s\n",
					w.ID, w.Workspace, state, w.Frame.W, w.Frame.H, w.Frame.X, w.Frame.Y, w.Class, w.Title)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newDesktopScreenshotCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	var outPath string
	var windowID string
	var region string
	var maxWidth int

	cmd := &cobra.Command{
		Use:          "screenshot",
		Short:        "Capture a screenshot of the screen, a region, or a window",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if windowID != "" && region != "" {
				return usageErr("--window and --region cannot be combined")
			}
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()

			var b64, mediaType string
			var w, h int

			switch {
			case windowID != "":
				id, err := parseWindowID(windowID)
				if err != nil {
					return err
				}
				res, err := c.Peek(cmd.Context(), desktop.PeekRequest{ID: id, MaxWidth: maxWidth})
				if err != nil {
					return err
				}
				b64, mediaType, w, h = res.ImageBase64, res.MediaType, res.Width, res.Height

			case region != "":
				rect, err := parseRegionSpec(region)
				if err != nil {
					return err
				}
				rawIn, _ := json.Marshal(map[string]any{
					"region": []int{rect[0], rect[1], rect[0] + rect[2], rect[1] + rect[3]},
				})
				resp, err := c.Computer(cmd.Context(), desktop.ComputerRequest{
					Scale:    1.0,
					MaxWidth: maxWidth,
					Actions:  []desktop.ComputerAction{{Name: "zoom", Input: rawIn}},
				})
				if err != nil {
					return err
				}
				if len(resp.Results) == 0 || !resp.Results[0].OK {
					return fmt.Errorf("screenshot failed: %s", firstComputerErr(resp))
				}
				r := resp.Results[0]
				b64, mediaType, w, h = r.ImageBase64, r.MediaType, r.Width, r.Height

			default:
				resp, err := c.Computer(cmd.Context(), desktop.ComputerRequest{
					MaxWidth: maxWidth,
					Actions:  []desktop.ComputerAction{{Name: "screenshot"}},
				})
				if err != nil {
					return err
				}
				if len(resp.Results) == 0 || !resp.Results[0].OK {
					return fmt.Errorf("screenshot failed: %s", firstComputerErr(resp))
				}
				r := resp.Results[0]
				b64, mediaType, w, h = r.ImageBase64, r.MediaType, r.Width, r.Height
			}

			return writeCapturedImage(cmd, outPath, b64, mediaType, w, h)
		},
	}
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "write image to this path ('-' for stdout; default creates a temp file)")
	cmd.Flags().StringVar(&windowID, "window", "", "capture only this window ID (hex or decimal)")
	cmd.Flags().StringVar(&region, "region", "", "capture region x,y,w,h in native pixels")
	cmd.Flags().IntVar(&maxWidth, "max", desktop.MaxScreenshotWidth, "maximum width in pixels")
	return cmd
}

func newDesktopPeekCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	var outPath string
	var maxWidth int
	cmd := &cobra.Command{
		Use:          "peek <window-id>",
		Short:        "Capture one window's pixels even when occluded",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseWindowID(args[0])
			if err != nil {
				return err
			}
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()
			res, err := c.Peek(cmd.Context(), desktop.PeekRequest{ID: id, MaxWidth: maxWidth})
			if err != nil {
				return err
			}
			return writeCapturedImage(cmd, outPath, res.ImageBase64, res.MediaType, res.Width, res.Height)
		},
	}
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "write image to this path ('-' for stdout; default creates a temp file)")
	cmd.Flags().IntVar(&maxWidth, "max", desktop.MaxScreenshotWidth, "maximum width in pixels")
	return cmd
}

func newDesktopClickCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	var button string
	var doubleClick bool
	var tripleClick bool
	var windowID string

	cmd := &cobra.Command{
		Use:          "click <x> <y>",
		Short:        "Click at coordinates (screen-relative, or window-relative with --window)",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			x, err := strconv.Atoi(args[0])
			if err != nil {
				return usageErr("invalid x coordinate %q", args[0])
			}
			y, err := strconv.Atoi(args[1])
			if err != nil {
				return usageErr("invalid y coordinate %q", args[1])
			}
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()

			if windowID != "" {
				id, err := parseWindowID(windowID)
				if err != nil {
					return err
				}
				wins, err := c.Windows(cmd.Context())
				if err != nil {
					return err
				}
				found := false
				for _, w := range wins {
					if w.ID == id {
						x += w.Client.X
						y += w.Client.Y
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("window 0x%x not found", id)
				}
			}

			action := "left_click"
			switch strings.ToLower(button) {
			case "", "left":
				if tripleClick {
					action = "triple_click"
				} else if doubleClick {
					action = "double_click"
				}
			case "right":
				action = "right_click"
			case "middle":
				action = "middle_click"
			default:
				return usageErr("invalid --button %q (left|right|middle)", button)
			}

			rawIn, _ := json.Marshal(map[string]any{"coordinate": []int{x, y}})
			resp, err := c.Computer(cmd.Context(), desktop.ComputerRequest{
				Scale:     1.0,
				AllowAct:  boolPtr(true),
				SkipYield: cliSkipYield(),
				Actions:   []desktop.ComputerAction{{Name: action, Input: rawIn}},
			})
			if err != nil {
				return err
			}
			if len(resp.Results) == 0 || !resp.Results[0].OK {
				return fmt.Errorf("click failed: %s", firstComputerErr(resp))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&button, "button", "left", "mouse button: left, right, or middle")
	cmd.Flags().BoolVar(&doubleClick, "double", false, "double-click")
	cmd.Flags().BoolVar(&tripleClick, "triple", false, "triple-click")
	cmd.Flags().StringVar(&windowID, "window", "", "interpret coordinates relative to this window's client area")
	return cmd
}

func newDesktopTypeCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	return &cobra.Command{
		Use:          "type <text>",
		Short:        "Type UTF-8 text into the focused window",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()
			rawIn, _ := json.Marshal(map[string]any{"text": args[0]})
			resp, err := c.Computer(cmd.Context(), desktop.ComputerRequest{
				AllowAct:  boolPtr(true),
				SkipYield: cliSkipYield(),
				Actions:   []desktop.ComputerAction{{Name: "type", Input: rawIn}},
			})
			if err != nil {
				return err
			}
			if len(resp.Results) == 0 || !resp.Results[0].OK {
				return fmt.Errorf("type failed: %s", firstComputerErr(resp))
			}
			return nil
		},
	}
}

func newDesktopKeyCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	return &cobra.Command{
		Use:          "key <combo>",
		Short:        "Press a key or modifier combo (e.g. Return, ctrl+l, Alt+F4)",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()
			rawIn, _ := json.Marshal(map[string]any{"text": args[0]})
			resp, err := c.Computer(cmd.Context(), desktop.ComputerRequest{
				AllowAct:  boolPtr(true),
				SkipYield: cliSkipYield(),
				Actions:   []desktop.ComputerAction{{Name: "key", Input: rawIn}},
			})
			if err != nil {
				return err
			}
			if len(resp.Results) == 0 || !resp.Results[0].OK {
				return fmt.Errorf("key failed: %s", firstComputerErr(resp))
			}
			return nil
		},
	}
}

func newDesktopScrollCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	var direction string
	var amount int
	cmd := &cobra.Command{
		Use:          "scroll [x y]",
		Short:        "Scroll up, down, left, or right (optionally at x y)",
		SilenceUsage: true,
		Args:         cobra.RangeArgs(0, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				return usageErr("scroll takes either no coordinates or both x and y")
			}
			payload := map[string]any{
				"scroll_direction": direction,
				"scroll_amount":    amount,
			}
			if len(args) == 2 {
				x, err := strconv.Atoi(args[0])
				if err != nil {
					return usageErr("invalid x coordinate %q", args[0])
				}
				y, err := strconv.Atoi(args[1])
				if err != nil {
					return usageErr("invalid y coordinate %q", args[1])
				}
				payload["coordinate"] = []int{x, y}
			}
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()
			rawIn, _ := json.Marshal(payload)
			resp, err := c.Computer(cmd.Context(), desktop.ComputerRequest{
				Scale:     1.0,
				AllowAct:  boolPtr(true),
				SkipYield: cliSkipYield(),
				Actions:   []desktop.ComputerAction{{Name: "scroll", Input: rawIn}},
			})
			if err != nil {
				return err
			}
			if len(resp.Results) == 0 || !resp.Results[0].OK {
				return fmt.Errorf("scroll failed: %s", firstComputerErr(resp))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&direction, "direction", "down", "scroll direction: up, down, left, right")
	cmd.Flags().IntVar(&amount, "amount", 3, "scroll clicks")
	return cmd
}

func newDesktopDragCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	return &cobra.Command{
		Use:          "drag <x1> <y1> <x2> <y2>",
		Short:        "Left-click drag from (x1, y1) to (x2, y2)",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(4),
		RunE: func(cmd *cobra.Command, args []string) error {
			var nums [4]int
			for i, a := range args {
				v, err := strconv.Atoi(a)
				if err != nil {
					return usageErr("invalid coordinate %q", a)
				}
				nums[i] = v
			}
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()
			rawIn, _ := json.Marshal(map[string]any{
				"start_coordinate": []int{nums[0], nums[1]},
				"coordinate":       []int{nums[2], nums[3]},
			})
			resp, err := c.Computer(cmd.Context(), desktop.ComputerRequest{
				Scale:     1.0,
				AllowAct:  boolPtr(true),
				SkipYield: cliSkipYield(),
				Actions:   []desktop.ComputerAction{{Name: "left_click_drag", Input: rawIn}},
			})
			if err != nil {
				return err
			}
			if len(resp.Results) == 0 || !resp.Results[0].OK {
				return fmt.Errorf("drag failed: %s", firstComputerErr(resp))
			}
			return nil
		},
	}
}

func newDesktopWindowCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	return &cobra.Command{
		Use:          "window <id> <focus|raise|minimize|maximize|unmaximize|fullscreen|close|move|resize|to_workspace> [args...]",
		Short:        "Manage a desktop window",
		SilenceUsage: true,
		Args:         cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseWindowID(args[0])
			if err != nil {
				return err
			}
			action := strings.ToLower(strings.TrimSpace(args[1]))
			req := desktop.WindowActionRequest{ID: id, Action: action, SkipYield: cliSkipYield()}
			switch action {
			case "move":
				if len(args) != 4 {
					return usageErr("window move requires <id> move <x> <y>")
				}
				x, err1 := strconv.Atoi(args[2])
				y, err2 := strconv.Atoi(args[3])
				if err1 != nil || err2 != nil {
					return usageErr("window move x and y must be integers")
				}
				req.X, req.Y = x, y
			case "resize":
				if len(args) != 4 {
					return usageErr("window resize requires <id> resize <w> <h>")
				}
				w, err1 := strconv.Atoi(args[2])
				h, err2 := strconv.Atoi(args[3])
				if err1 != nil || err2 != nil {
					return usageErr("window resize w and h must be integers")
				}
				req.W, req.H = w, h
			case "to_workspace":
				if len(args) != 3 {
					return usageErr("window to_workspace requires <id> to_workspace <index>")
				}
				ws, err := strconv.Atoi(args[2])
				if err != nil {
					return usageErr("workspace must be an integer")
				}
				req.Workspace = ws
			}
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()
			return c.WindowAction(cmd.Context(), req)
		},
	}
}

func newDesktopOpenCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	var asApp bool
	cmd := &cobra.Command{
		Use:          "open <url-or-app>",
		Short:        "Open a URL (via xdg-open) or a .desktop application",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, done, err := getClient()
			if err != nil {
				return err
			}
			defer done()
			target := strings.TrimSpace(args[0])
			req := desktop.OpenRequest{SkipYield: cliSkipYield()}
			if !asApp && (strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "about:")) {
				req.URL = target
			} else {
				req.App = target
			}
			return c.Open(cmd.Context(), req)
		},
	}
	cmd.Flags().BoolVar(&asApp, "app", false, "treat argument as a .desktop application ID")
	return cmd
}

func newDesktopClipboardCmd(getClient func() (*desktop.Client, func(), error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "clipboard",
		Short: "Read or write the desktop clipboard",
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:          "get",
			Short:        "Print the current desktop clipboard contents",
			SilenceUsage: true,
			Args:         cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				c, done, err := getClient()
				if err != nil {
					return err
				}
				defer done()
				res, err := c.ReadClipboard(cmd.Context())
				if err != nil {
					return err
				}
				_, err = io.WriteString(cmd.OutOrStdout(), res.Text)
				return err
			},
		},
		&cobra.Command{
			Use:          "set [text]",
			Short:        "Set the desktop clipboard (reads stdin if text is omitted)",
			SilenceUsage: true,
			Args:         cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				var text string
				if len(args) == 1 {
					text = args[0]
				} else {
					b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), desktop.MaxClipboardBytes+1))
					if err != nil {
						return err
					}
					if len(b) > desktop.MaxClipboardBytes {
						return usageErr("clipboard text exceeds %d bytes", desktop.MaxClipboardBytes)
					}
					text = string(b)
				}
				c, done, err := getClient()
				if err != nil {
					return err
				}
				defer done()
				return c.SetClipboard(cmd.Context(), desktop.ClipboardPayload{
					Text:      text,
					SkipYield: cliSkipYield(),
				})
			},
		},
	)
	return cmd
}

func newDesktopBrowserCmd() *cobra.Command {
	var profileDir string
	var tabID string

	cmd := &cobra.Command{
		Use:   "browser",
		Short: "Inspect and drive Chromium through loopback CDP",
	}
	cmd.PersistentFlags().StringVar(&profileDir, "profile-dir", "", "Chromium profile directory containing DevToolsActivePort (default ~/.config/chromium-desktop)")

	cmd.AddCommand(
		&cobra.Command{
			Use:          "tabs",
			Short:        "List open Chromium tabs",
			SilenceUsage: true,
			Args:         cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				cdp, err := desktop.DiscoverCDP(profileDir)
				if err != nil {
					return err
				}
				tabs, err := cdp.Tabs(cmd.Context())
				if err != nil {
					return err
				}
				if outputFlag == "json" {
					return writeIndentedJSON(cmd.OutOrStdout(), tabs)
				}
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
				_, _ = fmt.Fprintln(tw, "ID\tTITLE\tURL")
				for _, t := range tabs {
					_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", t.ID, t.Title, t.URL)
				}
				return tw.Flush()
			},
		},
		&cobra.Command{
			Use:          "open <url>",
			Short:        "Open a new Chromium tab at url",
			SilenceUsage: true,
			Args:         cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				cdp, err := desktop.DiscoverCDP(profileDir)
				if err != nil {
					return err
				}
				tab, err := cdp.OpenTab(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				if outputFlag == "json" {
					return writeIndentedJSON(cmd.OutOrStdout(), tab)
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", tab.ID, tab.URL)
				return nil
			},
		},
		&cobra.Command{
			Use:          "text",
			Short:        "Extract visible page text from a Chromium tab",
			SilenceUsage: true,
			Args:         cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				cdp, err := desktop.DiscoverCDP(profileDir)
				if err != nil {
					return err
				}
				txt, err := cdp.PageText(cmd.Context(), tabID)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), txt)
				return err
			},
		},
		&cobra.Command{
			Use:          "eval <expression>",
			Short:        "Evaluate a JavaScript expression in a Chromium tab",
			SilenceUsage: true,
			Args:         cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				cdp, err := desktop.DiscoverCDP(profileDir)
				if err != nil {
					return err
				}
				val, err := cdp.Eval(cmd.Context(), tabID, args[0])
				if err != nil {
					return err
				}
				return writeIndentedJSON(cmd.OutOrStdout(), val)
			},
		},
	)
	cmd.PersistentFlags().StringVar(&tabID, "tab", "", "target tab ID or prefix (default first open tab)")
	return cmd
}

func newDesktopPrivacyCmd() *cobra.Command {
	var privacyFile string
	cmd := &cobra.Command{
		Use:          "privacy <on|off|status>",
		Short:        "Pause or resume TeknoirBot's view and control of this desktop",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			action := strings.ToLower(strings.TrimSpace(args[0]))
			switch action {
			case "on":
				if inCouncilTurn() {
					return newErr(codeUsage, "%q is not from inside a council turn: only the person may change privacy pause.", "tnctl desktop privacy on")
				}
				if err := os.MkdirAll(filepath.Dir(privacyFile), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(privacyFile, []byte("paused\n"), 0o644); err != nil {
					return err
				}
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Privacy pause is ON: TeknoirBot cannot see or use this desktop.")
				return nil
			case "off":
				if inCouncilTurn() {
					return newErr(codeUsage, "%q is not from inside a council turn: only the person may change privacy pause.", "tnctl desktop privacy off")
				}
				if err := os.Remove(privacyFile); err != nil && !os.IsNotExist(err) {
					return err
				}
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Privacy pause is OFF.")
				return nil
			case "status":
				if _, err := os.Stat(privacyFile); err == nil {
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), "on")
				} else {
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), "off")
				}
				return nil
			default:
				return usageErr("invalid privacy action %q (on|off|status)", args[0])
			}
		},
	}
	cmd.Flags().StringVar(&privacyFile, "privacy-file", defaultPrivacyFile(), "privacy pause marker file")
	return cmd
}

func parseWindowID(s string) (uint32, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 0, 32)
	if err != nil || v == 0 {
		return 0, usageErr("invalid window ID %q", s)
	}
	return uint32(v), nil
}

func parseRegionSpec(s string) ([4]int, error) {
	var out [4]int
	parts := strings.Split(strings.TrimSpace(s), ",")
	if len(parts) != 4 {
		return out, usageErr("invalid --region %q (expected x,y,w,h)", s)
	}
	for i, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return out, usageErr("invalid --region %q: %v", s, err)
		}
		out[i] = v
	}
	if out[2] <= 0 || out[3] <= 0 {
		return out, usageErr("--region width and height must be positive")
	}
	return out, nil
}

func firstComputerErr(resp desktop.ComputerResponse) string {
	for _, r := range resp.Results {
		if !r.OK && r.Error != "" {
			return r.Error
		}
	}
	return http.StatusText(http.StatusInternalServerError)
}

func writeCapturedImage(cmd *cobra.Command, outPath, b64, mediaType string, w, h int) error {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return fmt.Errorf("decode image: %w", err)
	}
	if outPath == "-" {
		_, err = cmd.OutOrStdout().Write(raw)
		return err
	}
	ext := ".png"
	if mediaType == "image/jpeg" {
		ext = ".jpg"
	}
	target := strings.TrimSpace(outPath)
	if target == "" {
		f, err := os.CreateTemp("", "tnctl-desktop-*"+ext)
		if err != nil {
			return err
		}
		target = f.Name()
		if _, err := f.Write(raw); err != nil {
			_ = f.Close()
			_ = os.Remove(target)
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	} else {
		if err := os.WriteFile(target, raw, 0o644); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s (%dx%d %s)\n", target, w, h, mediaType)
	return nil
}

func writeIndentedJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
