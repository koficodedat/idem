package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/imageinputs"
	"github.com/koficodedat/idem/internal/initcmd"
	"github.com/koficodedat/idem/internal/version"
)

func newImage() *cobra.Command {
	img := &cobra.Command{Use: "image", Short: "Work with the gate image"}
	var dir string
	inputs := &cobra.Command{
		Use:   "inputs",
		Short: "Print the image inputs hash of the files in the current directory",
		Long: "Prints the hash of what .idem.yml declares under image.inputs, read from the working directory.\n" +
			"The image workflow runs this same command, so local runs and image builds agree on the hash.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := app.LoadConfig(filepath.Join(dir, config.FileName), version.Version)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			h, err := imageinputs.Hash(os.DirFS(dir), c.Image.Inputs)
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), h)
			return err
		},
	}
	inputs.Flags().StringVarP(&dir, "dir", "C", ".", "repository root")
	check := &cobra.Command{
		Use:   "check",
		Short: "Check that an init-written .idem/Dockerfile bakes the versions the repo declares",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := initcmd.CheckDockerfile(os.DirFS(dir)); err != nil {
				return &ExitError{Code: ExitFailed, Err: err}
			}
			fmt.Fprintln(cmd.OutOrStdout(), ".idem/Dockerfile matches .nvmrc, packageManager and the Playwright version")
			return nil
		},
	}
	check.Flags().StringVarP(&dir, "dir", "C", ".", "repository root")
	img.AddCommand(inputs, check, newImagePull(), newImageBump())
	return img
}

func newImagePull() *cobra.Command {
	return &cobra.Command{
		Use:   "pull",
		Short: "Pull the gate image for this machine's platform (the git hooks never pull)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			sha, err := a.Repo.Head()
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			ref, err := a.PullImage(cmd.Context(), sha, cmd.ErrOrStderr())
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			fmt.Fprintln(cmd.OutOrStdout(), "ready: "+ref)
			return nil
		},
	}
}

func newImageBump() *cobra.Command {
	var pr int
	var tag string
	c := &cobra.Command{
		Use:   "bump",
		Short: "Pin the image built for the working tree's image inputs into .idem.yml",
		Long: "Finds the image the image workflow built for the current image inputs (tag inputs-<hash>, or\n" +
			"pr-<n>-<hash> with --pr), checks its dev.idem.inputs label against the inputs, and writes the index\n" +
			"and per-platform digests into .idem.yml. Commit the change like any other.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd)
			if err != nil {
				return err
			}
			ref, err := a.Bump(cmd.Context(), pr, tag, cmd.ErrOrStderr())
			if err != nil {
				return &ExitError{Code: ExitUsage, Err: err}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "pinned %s in %s (every platform's dev.idem.inputs label checked; build provenance is not verified: artifact attestations need a public repository or GitHub Enterprise Cloud)\n", ref, config.FileName)
			return nil
		},
	}
	c.Flags().IntVar(&pr, "pr", 0, "use the image built on this pull request (pr-<n>-<hash>)")
	c.Flags().StringVar(&tag, "tag", "", "use this image tag (as the image workflow printed it)")
	return c
}
