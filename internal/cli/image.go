package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/imageinputs"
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
			c, err := config.Load(filepath.Join(dir, config.FileName))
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
	img.AddCommand(inputs)
	return img
}
