package cmd

import (
	"github.com/juanjiTech/jframe/cmd/config"
	"github.com/juanjiTech/jframe/cmd/create"
	"github.com/juanjiTech/jframe/cmd/server"
	"github.com/spf13/cobra"
	"os"
)

var rootCmd = &cobra.Command{
	Use:          "sec-risk",
	SilenceUsage: true,
	Short:        "sec-risk 是安全风控 MCP 服务：内容安全（URL）、号码、账号、设备、IP 五类风险查询，基于 jframe 框架",
	Example:      "sec-risk server -c ./config.yaml",
}

func init() {
	rootCmd.AddCommand(server.StartCmd)
	rootCmd.AddCommand(config.StartCmd)
	rootCmd.AddCommand(create.StartCmd)
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		os.Exit(-1)
	}
}
