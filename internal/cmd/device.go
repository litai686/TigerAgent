package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/tigerAgent/tigerAgent/internal/client"
)

// deviceCmd manages this client's TLS identity. Desktop clients bundle the
// agent binary and call it once to mint a device key + self-signed client
// certificate, then load the DER files themselves.
var deviceCmd = &cobra.Command{
	Use:   "device",
	Short: "Show or create this device's Ed25519 client identity",
	Long: `Show or create this device's Ed25519 client identity.

The identity is an Ed25519 private key plus a self-signed clientAuth
certificate. The printed fingerprint is what an operator approves on the
server with ` + "`tigerAgent pair --approve`" + `. Losing the private key loses the
identity: there is no recovery code, the device must pair again.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		dir, _ := cmd.Flags().GetString("dir")
		name, _ := cmd.Flags().GetString("name")
		if dir == "" {
			return fmt.Errorf("--dir is required (the directory that should hold device.key and device.crt)")
		}
		if name == "" {
			host, _ := os.Hostname()
			name = host
		}
		if name == "" {
			name = "tigerAgent-client"
		}
		dev, err := client.LoadOrCreateDevice(dir, name)
		if err != nil {
			return err
		}
		keyPath, certPath := client.DevicePaths(dir)
		fmt.Println(dev.Fingerprint)
		fmt.Fprintf(cmd.ErrOrStderr(), "key:  %s\ncert: %s\n", keyPath, certPath)
		return nil
	},
}

func init() {
	deviceCmd.Flags().String("dir", "", "Directory holding device.key and device.crt")
	deviceCmd.Flags().String("name", "", "Device name embedded in the certificate (defaults to hostname)")
}
