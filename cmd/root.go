package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/cli/pkg/config"
)

var (
	cfgFile   string
	domain    string
	namespace string
	device    string
	asProfile string
)

// rootCmd represents the base command when called without any subcommands
var rootCmd = &cobra.Command{
	Use:   "tnctl",
	Short: "tnctl is a CLI for managing Teknoir cloud resources and devices",
	Long: `tnctl (Teknoir Control) provides a command-line interface to interact with
Teknoir's cloud platform and edge devices. It handles authentication,
device management, and namespace-scoped operations.`,
	// Errors are printed by Execute, which also picks the exit code.
	SilenceErrors: true,
	// botPreRun refuses, in bot mode, the commands a TeknoirBot may not run. No subcommand sets
	// its own PersistentPreRun(E); if one ever does, cobra runs only that one and this is skipped.
	PersistentPreRunE: botPreRun,
	Run: func(cmd *cobra.Command, args []string) {
		cmd.Help()
	},
}

// versionCmd prints the installed release, as --version does.
var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print the tnctl version",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		cmd.Printf("tnctl %s\n", Version)
	},
}

func init() {
	rootCmd.AddCommand(versionCmd)
	// approval and host are a bot's own command groups; bot mode allows them (they are not in
	// botRefused).
	rootCmd.AddCommand(newApprovalCmd(defaultEnv), newHostCmd(defaultEnv))
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
func Execute() {
	api.Version = Version
	// The approval wait counts from here, so a bot's whole command stays inside the caller's limit.
	api.ProcessStart = time.Now()
	// --version and `tnctl version`: which release is installed (goreleaser stamps it; "dev" otherwise)
	rootCmd.Version = Version
	rootCmd.SetVersionTemplate("tnctl {{.Version}}\n")
	err := rootCmd.Execute()
	if err != nil {
		var ee *exitError
		if errors.As(err, &ee) {
			os.Exit(ee.code)
		}
		// cobra does not print errors (rootCmd.SilenceErrors): the exit code and the
		// error format (-o json) are decided here.
		writeError(os.Stderr, err, outputFlag)
		code := exitCodeOf(err)
		var unsupported *api.UnsupportedPlatformError
		if code == codeUsage && outputFlag != "json" && !errors.As(err, &unsupported) {
			fmt.Fprintln(os.Stderr, "Run the command with --help for usage and examples.")
		}
		os.Exit(code)
	}
}

func init() {
	cobra.OnInitialize(initConfig)

	// Persistent flags that are available to every subcommand
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default is $HOME/.tnctl.yaml)")
	rootCmd.PersistentFlags().StringVarP(&domain, "domain", "d", "", "Teknoir domain (e.g., teknoir.cloud)")
	rootCmd.PersistentFlags().StringVarP(&namespace, "namespace", "n", "", "Target namespace")
	rootCmd.PersistentFlags().StringVar(&device, "device", "", "Target device ID")
	rootCmd.PersistentFlags().StringVar(&asProfile, "as", "", "Act as a named profile on a shared bot computer (\"me\" uses ~/.config/tnctl/personal.yaml)")
	rootCmd.PersistentFlags().BoolVar(&config.Debug, "debug", false, "Enable debug output")
	rootCmd.PersistentFlags().StringVarP(&outputFlag, "output", "o", "", "Output format of the commands that support it: table, json or yaml (default table); other commands ignore it. council role export prints YAML only; chat, chat threads, council role list, council roster list, desktop windows, routine list, routine runs and mqtt stream|sample take --json instead. Data goes to stdout, progress to stderr")
	rootCmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageErr("%v", err) })

	bindViper()
}

// bindViper gives viper its defaults and binds the persistent flags and environment variables to
// it. init calls it once; a test that resets viper (viper.Reset) calls it again.
func bindViper() {
	viper.SetDefault("domain", config.DefaultConfig().Domain)

	// Bind flags to viper
	viper.BindPFlag("domain", rootCmd.PersistentFlags().Lookup("domain"))
	viper.BindPFlag("flag_namespace", rootCmd.PersistentFlags().Lookup("namespace"))
	viper.BindPFlag("flag_device", rootCmd.PersistentFlags().Lookup("device"))

	// Bind environment variables
	viper.BindEnv("flag_namespace", "TNCTL_NAMESPACE")
	viper.BindEnv("flag_device", "TNCTL_DEVICE")
}

// initConfig reads in config file and ENV variables if set.
func initConfig() {
	// Explicit personal profile (--as me or TNCTL_PROFILE=me): read ~/.config/tnctl/personal.yaml
	// without auto-creating it, bypassing relay mode (never direct bot mode).
	if direct, _, _, _ := directBotEnabled(); !direct {
		if personal, err := personalProfileActive(); err == nil && personal {
			p, err := personalConfigPath()
			cobra.CheckErr(err)
			viper.SetConfigType("yaml")
			viper.SetConfigFile(p)
			viper.AutomaticEnv()
			viper.SetEnvPrefix("TNCTL")
			_ = viper.ReadInConfig()
			return
		}
	}
	// A bot reads no config file and writes none: its fleet needs neither, and the creating notice
	// below must not reach the stdout an agent parses as JSON.
	if on, _, _, _ := botEnabled(); on {
		return
	}
	if cfgFile != "" {
		// Use config file from the flag. A file without extension (also a dotfile such as .tnctlrc)
		// is YAML, as Save writes it.
		viper.SetConfigFile(cfgFile)
		viper.SetConfigType(config.FileType(cfgFile))
	} else {
		// Find home directory.
		home, err := os.UserHomeDir()
		cobra.CheckErr(err)

		// The default config is $HOME/.tnctl.yaml. It is named, not searched for: a search path
		// outlives the run that added it, and a process that reads two HOMEs (the test binary) would
		// otherwise keep reading the first one it found.
		viper.SetConfigType("yaml")
		viper.SetConfigFile(filepath.Join(home, ".tnctl.yaml"))
	}

	viper.AutomaticEnv() // read in environment variables that match
	viper.SetEnvPrefix("TNCTL")

	// If a config file is found, read it in.
	if err := viper.ReadInConfig(); err == nil {
		// Config file found and read successfully
	} else {
		// If no config file found, create a default one
		createDefaultConfig(viper.ConfigFileUsed())
		// Try to read it back in so viper knows where to write to later
		_ = viper.ReadInConfig()
	}
}

// createDefaultConfig creates the config file this run reads and Save writes (path: --config or
// ~/.tnctl.yaml) when it is not there.
func createDefaultConfig(path string) {
	if path == "" {
		return
	}
	// Only create if it doesn't exist
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		return
	}
	// The notice goes to stderr: stdout is the command's data, also with -o json.
	fmt.Fprintf(os.Stderr, "Creating default configuration file at %s\n", path)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)

	// The file will hold the login's tokens: it is the user's alone (0600). It is written from a
	// viper of its own with the default domain only, never from the global viper, whose settings
	// also hold this run's flags and environment (-n, TNCTL_NAMESPACE, --domain).
	v := viper.New()
	v.SetConfigPermissions(0o600)
	v.SetConfigType(config.FileType(path))
	v.Set("domain", config.DefaultConfig().Domain)
	if err := v.SafeWriteConfigAs(path); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating default config: %v\n", err)
	}
}
