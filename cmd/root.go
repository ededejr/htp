package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

func init() {
	rootCmd.CompletionOptions.DisableDefaultCmd = true
	rootCmd.SetHelpCommand(&cobra.Command{
		Use:    "__help",
		Hidden: true,
	})
}

var rootCmd = &cobra.Command{
	Use:   "htp [url]",
	Short: "make HTTP requests and run load tests",
	Long:  "htp is a cli tool for making and measuring http requests",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return cmd.Help()
		}

		config, err := buildRequestConfig(args[0], requestFlags)
		if err != nil {
			return err
		}

		return runRequestConfig(config)
	},
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
