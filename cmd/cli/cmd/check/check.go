/*
Copyright 2026 The RBG Authors.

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

// Package check reports whether a cluster satisfies an RBG release cutoff.
package check

import (
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

// NewCheckCmd returns the top-level check command.
func NewCheckCmd(cf *genericclioptions.ConfigFlags) *cobra.Command {
	root := &cobra.Command{
		Use:               "check",
		Short:             "Report cluster readiness for RBG release cutoffs",
		Args:              cobra.NoArgs,
		SilenceUsage:      true,
		DisableAutoGenTag: true,
	}
	root.AddCommand(newCutoffCmd(cf))
	return root
}
