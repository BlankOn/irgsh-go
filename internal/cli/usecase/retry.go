package usecase

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/blankon/irgsh-go/internal/cli/domain"
)

func (u *CLIUsecase) RetryPipeline(ctx context.Context, pipelineID, arch string) (domain.RetryResponse, error) {
	if _, err := u.config.Load(); err != nil {
		return domain.RetryResponse{}, fmt.Errorf("%w: %w", ErrConfigMissing, err)
	}

	var err error
	if pipelineID == "" {
		pipelineID, err = u.pipelines.LoadRetryID()
		if err != nil || pipelineID == "" {
			return domain.RetryResponse{}, ErrPipelineIDMissing
		}
	}

	fmt.Println("Retrying pipeline " + pipelineID + " ...")

	resp, err := u.chief.Retry(ctx, pipelineID, arch)
	if err != nil {
		return domain.RetryResponse{}, err
	}
	if resp.Error != "" {
		return domain.RetryResponse{}, errors.New(resp.Error)
	}

	fmt.Println("Pipeline " + resp.PipelineID + " has been queued for retry")
	if arch != "" && len(resp.Builds) == 0 {
		fmt.Println("Warning: this irgsh-chief is too old to choose an architecture, so --arch was ignored")
	}

	if err := u.pipelines.SaveRetryID(resp.PipelineID); err != nil {
		log.Printf("warning: failed to save retry pipeline ID: %v", err)
	}

	return resp, nil
}
