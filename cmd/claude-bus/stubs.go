package main

import "github.com/spf13/cobra"

func hookCmd() *cobra.Command         { return &cobra.Command{Use: "hook", Hidden: true} }
func installHooksCmd() *cobra.Command { return &cobra.Command{Use: "install-hooks", Hidden: true} }
func doctorCmd() *cobra.Command       { return &cobra.Command{Use: "doctor", Hidden: true} }
func mcpConfigCmd() *cobra.Command    { return &cobra.Command{Use: "mcp-config", Hidden: true} }
