package main

import (
	"context"
	"fmt"

	"github.com/blankon/irgsh-go/internal/cli/domain"
	"github.com/blankon/irgsh-go/internal/cli/usecase"
	"github.com/urfave/cli"
)

// CLIService defines the operations available to CLI command handlers.
type CLIService interface {
	SaveConfig(cfg domain.Config) error
	SubmitPackage(ctx context.Context, params domain.SubmitParams) (domain.SubmitResponse, error)
	PackageStatus(ctx context.Context, pipelineID string) (domain.PackageStatus, error)
	PackageLog(ctx context.Context, pipelineID string) (buildLog, repoLog string, err error)
	SubmitISO(ctx context.Context, dist, branch string, noCache bool) (domain.SubmitResponse, error)
	ISOStatus(ctx context.Context, pipelineID string) (domain.ISOStatus, error)
	ISOLog(ctx context.Context, pipelineID string) (string, error)
	SubmitImport(ctx context.Context, params domain.ImportParams) (domain.SubmitResponse, error)
	ImportStatus(ctx context.Context, pipelineID string) (domain.ImportStatus, error)
	ImportLog(ctx context.Context, pipelineID string) (string, error)
	RetryPipeline(ctx context.Context, pipelineID, arch string) (domain.RetryResponse, error)
	CancelPipeline(ctx context.Context, pipelineID string) (domain.CancelResponse, error)
	PruneTmp() (domain.PruneResult, error)
	UpdateCLI(ctx context.Context) error
}

func buildApp(ctx context.Context, svc CLIService, version string) *cli.App {
	app := cli.NewApp()
	app.Name = "irgsh-go"
	app.Usage = "irgsh-go distributed packager"
	app.Author = "BlankOn Developer"
	app.Email = "blankon-dev@googlegroups.com"
	app.Version = version

	app.Commands = []cli.Command{
		{
			Name:  "config",
			Usage: "Configure irgsh-cli",
			Flags: []cli.Flag{
				cli.StringFlag{
					Name:  "chief",
					Usage: "Chief address",
				},
				cli.StringFlag{
					Name:  "key",
					Usage: "Maintainer signing key",
				},
			},
			Action: configAction(svc),
		},
		{
			Name:  "package",
			Usage: "Submit a package build job, or use subcommands (status, log)",
			Flags: []cli.Flag{
				cli.StringFlag{
					Name:  "dist",
					Usage: "Target distribution to build for and publish into, e.g. verbeek (required)",
				},
				cli.StringFlag{
					Name:  "source",
					Usage: "Source URL",
				},
				cli.StringFlag{
					Name:  "package",
					Usage: "Package URL",
				},
				cli.StringFlag{
					Name:  "component",
					Usage: "Repository component",
				},
				cli.StringFlag{
					Name:  "package-branch",
					Usage: "Package git branch",
				},
				cli.StringFlag{
					Name:  "source-branch",
					Usage: "Source git branch",
				},
				cli.BoolFlag{
					Name:  "experimental",
					Usage: "Enable experimental flag",
				},
				cli.BoolFlag{
					Name:  "ignore-checks",
					Usage: "Ignore all validation check and restriction",
				},
				cli.BoolFlag{
					Name:  "force-version",
					Usage: "Force overwrite existing package version in repository",
				},
				cli.StringFlag{
					Name:  "arch",
					Usage: "Architecture(s) to build, comma or space separated (default: all that the distribution builds)",
				},
				cli.BoolFlag{
					Name:  "skip-local-build",
					Usage: "Do not verify the package with a local binary build before submitting",
				},
			},
			Action: packageSubmitAction(ctx, svc),
			Subcommands: []cli.Command{
				{
					Name:   "status",
					Usage:  "Check status of a package build pipeline",
					Action: packageStatusAction(ctx, svc),
				},
				{
					Name:   "log",
					Usage:  "Read the logs of a package build pipeline",
					Action: packageLogAction(ctx, svc),
				},
			},
		},
		{
			Name:  "retry",
			Usage: "Retry a failed pipeline, e.g. irgsh-cli retry --arch arm64 <pipeline-id>",
			Flags: []cli.Flag{
				cli.StringFlag{
					Name:  "arch",
					Usage: "Build this architecture of the submission, even if it was not built before (default: the architecture of the given pipeline)",
				},
			},
			Action: retryAction(ctx, svc),
		},
		{
			Name: "cancel",
			Usage: "Cancel a queued or running job, e.g. irgsh-cli cancel <pipeline-id>. " +
				"A package pipeline that has reached its repo stage cannot be cancelled: " +
				"interrupting reprepro can corrupt the repository database",
			Action: cancelAction(ctx, svc),
		},
		{
			Name:  "build-iso",
			Usage: "Submit an ISO build job, or use subcommands (status, log)",
			Flags: []cli.Flag{
				cli.StringFlag{
					Name:  "dist",
					Usage: "Target distribution to build the ISO for, e.g. verbeek (required)",
				},
				cli.StringFlag{
					Name:  "branch",
					Usage: "Live build git branch name, e.g. without-praya (required)",
				},
				cli.BoolFlag{
					Name:  "no-cache",
					Usage: "Clear the reusable live-build directories (cache, chroot, auto, local) before building",
				},
			},
			Action: isoSubmitAction(ctx, svc),
			Subcommands: []cli.Command{
				{
					Name:   "status",
					Usage:  "Check status of an ISO build pipeline",
					Action: isoStatusAction(ctx, svc),
				},
				{
					Name:   "log",
					Usage:  "Read the logs of an ISO build pipeline",
					Action: isoLogAction(ctx, svc),
				},
			},
		},
		{
			Name:  "import",
			Usage: "Import already built packages from another Debian repository",
			Flags: []cli.Flag{
				cli.StringFlag{
					Name:  "source",
					Usage: "Base URL of the Debian repository to import from",
				},
				cli.StringFlag{
					Name:  "dist",
					Usage: "Our distribution to import the packages into, e.g. verbeek (required)",
				},
				cli.StringFlag{
					Name:  "source-dist",
					Usage: "Suite to import from in the source repository, e.g. sid (required)",
				},
				cli.StringFlag{
					Name:  "source-component",
					Usage: "Component to look in on the source side (default: main)",
				},
				cli.StringFlag{
					Name:  "package-name",
					Usage: "Package name(s) to import, comma or space separated",
				},
				cli.StringFlag{
					Name:  "component",
					Usage: "Component to import into on our side (default: main)",
				},
				cli.BoolFlag{
					Name:  "experimental",
					Usage: "Import into the experimental repository",
				},
				cli.BoolFlag{
					Name:  "force-version",
					Usage: "Re-inject even the exact version our repository already has (a different version, older or newer, is always replaced)",
				},
				cli.StringFlag{
					Name:  "keyring",
					Usage: "Absolute path on the repo worker to a keyring verifying the source repository",
				},
				cli.BoolFlag{
					Name:  "insecure",
					Usage: "Import from a repository whose Release file cannot be verified",
				},
				cli.BoolFlag{
					Name:  "dry-run",
					Usage: "Fetch and dependency-check the packages without injecting them",
				},
				cli.BoolFlag{
					Name:  "ignore-dependencies",
					Usage: "Import even when the packages are not installable on top of our repository",
				},
				cli.BoolFlag{
					Name:  "skip-check",
					Usage: "Do not resolve or check the packages against the target repository before submitting",
				},
				cli.BoolFlag{
					Name:  "yes, y",
					Usage: "Accept the extra packages a dependency resolution pulls in, without prompting",
				},
			},
			Action: importSubmitAction(ctx, svc),
			Subcommands: []cli.Command{
				{
					Name:   "status",
					Usage:  "Check status of an import pipeline",
					Action: importStatusAction(ctx, svc),
				},
				{
					Name:   "log",
					Usage:  "Read the logs of an import pipeline",
					Action: importLogAction(ctx, svc),
				},
			},
		},
		{
			Name: "prune",
			Usage: "Remove leftover working files from ~/.irgsh/tmp. " +
				"Do not run it while a package submission is in progress",
			Action: pruneAction(svc),
		},
		{
			Name:   "update",
			Usage:  "Update the irgsh-cli tool",
			Action: updateAction(ctx, svc),
		},
	}

	return app
}

func configAction(svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		cfg := domain.Config{
			ChiefAddress:         c.String("chief"),
			MaintainerSigningKey: c.String("key"),
		}
		if err := svc.SaveConfig(cfg); err != nil {
			return err
		}
		fmt.Println("irgsh-cli is successfully configured. Happy hacking!")
		return nil
	}
}

func pruneAction(svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		result, err := svc.PruneTmp()
		fmt.Printf("Removed %d item(s), freed %.1f MiB\n", result.Removed, float64(result.Bytes)/(1<<20))
		return err
	}
}

func packageSubmitAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		params := domain.SubmitParams{
			Dist:           c.String("dist"),
			PackageURL:     c.String("package"),
			SourceURL:      c.String("source"),
			Component:      c.String("component"),
			PackageBranch:  c.String("package-branch"),
			SourceBranch:   c.String("source-branch"),
			IsExperimental: c.Bool("experimental"),
			IgnoreChecks:   c.Bool("ignore-checks"),
			ForceVersion:   c.Bool("force-version"),
			SkipLocalBuild: c.Bool("skip-local-build"),
			Architectures:  usecase.SplitPackageNames(c.String("arch")),
		}
		_, err := svc.SubmitPackage(ctx, params)
		return err
	}
}

func packageStatusAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		pipelineID := c.Args().First()
		status, err := svc.PackageStatus(ctx, pipelineID)
		if err != nil {
			return err
		}
		fmt.Printf("Job Status:   %s\n", status.JobStatus)
		fmt.Printf("Build Status: %s\n", status.BuildStatus)
		fmt.Printf("Repo Status:  %s\n", status.RepoStatus)
		if len(status.Builds) > 1 {
			fmt.Println("\nArchitectures:")
			for _, build := range status.Builds {
				fmt.Printf("  %-8s %-10s build: %s, repo: %s\n", build.Arch, build.State, orDash(build.BuildStatus), orDash(build.RepoStatus))
				fmt.Printf("           %s\n", build.PipelineID)
			}
		}
		return nil
	}
}

func orDash(state string) string {
	if state == "" {
		return "-"
	}
	return state
}

func packageLogAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		pipelineID := c.Args().First()
		buildLog, repoLog, err := svc.PackageLog(ctx, pipelineID)
		if err != nil {
			return err
		}
		fmt.Println(buildLog)
		fmt.Println(repoLog)
		return nil
	}
}

func isoSubmitAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		_, err := svc.SubmitISO(ctx, c.String("dist"), c.String("branch"), c.Bool("no-cache"))
		return err
	}
}

func isoStatusAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		pipelineID := c.Args().First()
		status, err := svc.ISOStatus(ctx, pipelineID)
		if err != nil {
			return err
		}
		fmt.Printf("Job Status: %s\n", status.JobStatus)
		fmt.Printf("ISO Status: %s\n", status.ISOStatus)
		return nil
	}
}

func isoLogAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		pipelineID := c.Args().First()
		logResult, err := svc.ISOLog(ctx, pipelineID)
		if err != nil {
			return err
		}
		fmt.Println(logResult)
		return nil
	}
}

func importSubmitAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		params := domain.ImportParams{
			SourceURL:       c.String("source"),
			Dist:            c.String("dist"),
			SourceDist:      c.String("source-dist"),
			SourceComponent: c.String("source-component"),
			PackageNames:    usecase.SplitPackageNames(c.String("package-name")),
			Component:       c.String("component"),
			IsExperimental:  c.Bool("experimental"),
			ForceVersion:    c.Bool("force-version"),
			Insecure:        c.Bool("insecure"),
			KeyringPath:     c.String("keyring"),
			DryRun:          c.Bool("dry-run"),

			IgnoreDependencies: c.Bool("ignore-dependencies"),
			SkipCheck:          c.Bool("skip-check"),
			AssumeYes:          c.Bool("yes"),
		}
		_, err := svc.SubmitImport(ctx, params)
		return err
	}
}

func importStatusAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		pipelineID := c.Args().First()
		status, err := svc.ImportStatus(ctx, pipelineID)
		if err != nil {
			return err
		}
		fmt.Printf("Job Status: %s\n", status.JobStatus)
		fmt.Printf("Import Status: %s\n", status.ImportStatus)
		return nil
	}
}

func importLogAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		pipelineID := c.Args().First()
		logResult, err := svc.ImportLog(ctx, pipelineID)
		if err != nil {
			return err
		}
		fmt.Println(logResult)
		return nil
	}
}

func retryAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		pipelineID := c.Args().First()
		_, err := svc.RetryPipeline(ctx, pipelineID, c.String("arch"))
		return err
	}
}

func cancelAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		_, err := svc.CancelPipeline(ctx, c.Args().First())
		return err
	}
}

func updateAction(ctx context.Context, svc CLIService) cli.ActionFunc {
	return func(c *cli.Context) error {
		return svc.UpdateCLI(ctx)
	}
}
