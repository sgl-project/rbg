/*
Copyright 2025 The RBG Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cmd

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/klog/v2"
	"sigs.k8s.io/rbgs/cmd/cli/cmd/check"
	"sigs.k8s.io/rbgs/cmd/cli/cmd/migrate"
	"sigs.k8s.io/rbgs/cmd/cli/cmd/rollout"
	"sigs.k8s.io/rbgs/cmd/cli/cmd/status"
	"sigs.k8s.io/rbgs/version"
)

var (
	cf *genericclioptions.ConfigFlags
)

var rootCmd = &cobra.Command{
	Use:               "rbg [command]",
	Short:             "Kubectl plugin for RoleBasedGroup",
	SilenceUsage:      true,
	DisableAutoGenTag: true,
	Args:              cobra.MaximumNArgs(1),
	Version:           getVersion(),
}

func getVersion() string {
	return fmt.Sprintf(
		"RBG CLI Version: %s, git commit: %s, build date: %s",
		version.Version, version.GitCommit, version.BuildDate,
	)
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func init() {
	klog.InitFlags(nil)
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)

	flag.CommandLine.VisitAll(func(f *flag.Flag) {
		if f.Name != "v" {
			pflag.Lookup(f.Name).Hidden = true
		}
	})

	cf = genericclioptions.NewConfigFlags(true)
	cf.AddFlags(rootCmd.PersistentFlags())

	rootCmd.AddCommand(status.NewStatusCmd(cf))
	rootCmd.AddCommand(check.NewCheckCmd(cf))
	rootCmd.AddCommand(rollout.NewRolloutCmd(cf))
	rootCmd.AddCommand(migrate.NewMigrateCmd(cf))

	// Display "kubectl rbg" instead of "rbg" in usage/help output.
	// This is the standard approach used by kubectl plugins (e.g. krew).
	replacer := strings.NewReplacer(
		"{{.UseLine}}", "kubectl {{.UseLine}}",
		"{{.CommandPath}}", "kubectl {{.CommandPath}}",
	)
	rootCmd.SetUsageTemplate(replacer.Replace(rootCmd.UsageTemplate()))
	rootCmd.SetHelpTemplate(replacer.Replace(rootCmd.HelpTemplate()))
}
