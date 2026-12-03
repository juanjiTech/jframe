package server

import (
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/juanjiTech/jframe/cmd/server/modList"
	"github.com/juanjiTech/jframe/conf"
	"github.com/juanjiTech/jframe/core/kernel"
	"github.com/juanjiTech/jframe/core/logx"
	"github.com/juanjiTech/jframe/pkg/ip"
	"github.com/juanjiTech/jframe/pkg/sentry"
	"github.com/soheilhy/cmux"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var (
	configPath string
	// logLevels 为配置项 log.level 的取值。
	logLevels = map[string]zapcore.Level{
		"debug": zap.DebugLevel,
		"info":  zap.InfoLevel,
		"warn":  zap.WarnLevel,
		"error": zap.ErrorLevel,
		"panic": zap.PanicLevel,
		"fatal": zap.FatalLevel,
	}
	StartCmd = &cobra.Command{
		Use:     "server",
		Short:   "Start server",
		Example: "sec-risk server -c ./config.yaml",
		Run: func(cmd *cobra.Command, args []string) {
			log := logx.NameSpace("cmd.server")
			log.Info("loading config...")
			// Enable BindStruct to allow unmarshal env into a nested struct
			// https://github.com/spf13/viper/pull/1429
			viper.SetOptions(viper.ExperimentalBindStruct())
			// This line allows viper to use an env var like ORIGIN_VALUE to override the viper string "Origin.Value"
			viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
			viper.AutomaticEnv()
			err := conf.LoadConfig(configPath)
			if err != nil {
				log.Fatal(err)
			}
			log.Info("loading config complete")

			// 初始化全局 zap logger：之后所有模块日志才会输出，启动阶段的 panic 也能被记录
			logx.PreInit()
			level, ok := logLevels[conf.Get().Log.Level]
			if !ok {
				level = zap.DebugLevel
			}
			logx.Init(level)

			log.Info("init dep...")
			if conf.Get().SentryDsn != "" {
				sentry.Init()
			}
			defer func() {
				if err := recover(); err != nil {
					log.Errorw("panic", "error", err)
					// 启动失败必须以非零码退出，否则编排系统（如 docker restart=on-failure）不会重启
					os.Exit(1)
				}
			}()
			log.Info("init dep complete")

			log.Info("init kernel...")
			conn, err := net.Listen("tcp", fmt.Sprintf(":%s", conf.Get().Port))
			if err != nil {
				log.Errorw("failed to listen", "error", err)
				return
			}
			tcpMux := cmux.New(conn)
			log.Infow("start listening", "port", conf.Get().Port)
			k := kernel.New(kernel.Config{})
			k.Map(&conn, &tcpMux)
			// ModList is a list of module that you want to start
			// the place to add your module is in modList.go
			k.RegMod(modList.ModList...)
			k.Init()
			log.Info("init kernel complete")

			log.Info("init module...")
			err = k.StartModule()
			if err != nil {
				panic(err)
			}
			log.Info("init module complete")

			log.Info("starting Server...")
			k.Serve()
			go func() {
				_ = tcpMux.Serve()
			}()

			fmt.Println("Server run at:")
			fmt.Printf("-  Local:   http://localhost:%s\n", conf.Get().Port)
			for _, host := range ip.GetLocalHost() {
				fmt.Printf("-  Network: http://%s:%s\n", host, conf.Get().Port)
			}

			quit := make(chan os.Signal, 1)
			signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
			<-quit
			fmt.Println("Shutting down server...")

			err = k.Stop()
			if err != nil {
				panic(err)
			}
		},
	}
)

func init() {
	StartCmd.PersistentFlags().StringVarP(&configPath, "config", "c", "", "Start server with provided configuration file")
}
