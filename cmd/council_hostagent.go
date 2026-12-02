package cmd

import (
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/hostagent"
)

// newCouncilHostAgentCmd is "tnctl council host-agent": the server a TeknoirBot's computer runs for its
// VM, inside the privileged host-agent pod. It is not bot mode (it holds no key): it reads the bot API
// from $TEKNOIRBOT_API and forwards each caller's bearer token to it.
func newCouncilHostAgentCmd(e *cliEnv) *cobra.Command {
	var listen string
	cmd := &cobra.Command{
		Use:          "host-agent [--listen :8790]",
		Short:        "Run the bot's computer host agent (inside the host-agent pod only)",
		Hidden:       true,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		Long: `Run the host agent of a TeknoirBot's computer.

The agent runs one shell command at a time as root on the bot's VM, inside the privileged host-agent
pod (hostPID). It holds no key: every command it is asked to run is checked with the bot API using
the caller's own bearer token, and it runs the command only when the platform allows it. It serves
POST /v1/run and GET /healthz on --listen, and is the pod device-controller renders (not a person's
command).

$TEKNOIRBOT_API, $TEKNOIRBOT_NAMESPACE and $TEKNOIRBOT_NAME are required: the bot API base the
check, approval and result requests go to, and the bot this agent belongs to.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			apiBase := strings.TrimRight(strings.TrimSpace(os.Getenv(envBotAPI)), "/")
			if apiBase == "" {
				return usageErr("%s is not set: the host agent needs the bot API's base", envBotAPI)
			}
			botNamespace := strings.TrimSpace(os.Getenv(envBotNamespace))
			if botNamespace == "" {
				return usageErr("%s is not set: the host agent needs the bot's teamspace", envBotNamespace)
			}
			botName := strings.TrimSpace(os.Getenv(envBotName))
			if botName == "" {
				return usageErr("%s is not set: the host agent needs the bot's name", envBotName)
			}
			if listen == "" || !strings.Contains(listen, ":") {
				return usageErr("--listen must be an address such as :8790")
			}
			ctx, stop := signalContext(cmd.Context())
			defer stop()
			srv := hostagent.NewServer(apiBase, hostagent.NSEnter{}, nil)
			srv.BotNamespace, srv.BotName = botNamespace, botName
			srv.HTTP = &http.Client{Timeout: 60 * time.Second, CheckRedirect: hostagent.NoRedirect}
			srv.Poll = 2 * time.Second
			if err := srv.ListenAndServe(ctx, listen); err != nil {
				return classify(err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&listen, "listen", hostagent.DefaultListen, "the address to serve on")
	return cmd
}
