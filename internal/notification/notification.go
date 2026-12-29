package notification

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/blankon/irgsh-go/pkg/httputil"
)

// LogBaseURL is the base URL for accessing build/repo logs
// Change this constant if the IRGSH server URL changes
const LogBaseURL = "http://irgsh.blankonlinux.id"

// WebhookPayload represents the notification payload sent to webhook
type WebhookPayload struct {
	Title   string `json:"title"`
	Message string `json:"message"`
}

// JobNotificationInfo contains job details for notification
type JobNotificationInfo struct {
	PackageName    string
	PackageVersion string
	Maintainer     string
	// Dist is the distribution the job belongs to (verbeek, sinambung, ...).
	// With one builder/repo/iso instance per distribution, the notification is
	// otherwise ambiguous about which one a job ran on.
	Dist string
	Arch string
	// Component is the repository component the package goes into (main,
	// restricted, extras, ...) - the submission's own "component" field, not
	// to be confused with the dev/experimental suite split below.
	Component      string
	IsExperimental bool
	SourceURL      string
	SourceBranch   string
	PackageURL     string
	PackageBranch  string
}

// SendWebhook sends a notification to the configured webhook URL
// It retries up to 3 times with a 2-minute timeout per attempt
func SendWebhook(webhookURL, title, message string) error {
	if webhookURL == "" {
		log.Println("Notification webhook URL not configured, skipping notification")
		return nil
	}

	payload := WebhookPayload{
		Title:   title,
		Message: message,
	}

	client := &http.Client{
		Timeout: 2 * time.Minute,
	}

	maxRetries := 3
	var lastErr error

	err := httputil.PostJSONWithRetry(context.Background(), client, webhookURL, payload, maxRetries, 5*time.Second, func(attempt, maxAttempts int, err error) {
		var statusErr httputil.HTTPStatusError
		if errors.As(err, &statusErr) {
			lastErr = fmt.Errorf("notification webhook returned non-success status (attempt %d/%d): %d", attempt, maxAttempts, statusErr.StatusCode)
		} else {
			lastErr = fmt.Errorf("failed to send notification (attempt %d/%d): %v", attempt, maxAttempts, err)
		}
		log.Printf("%v", lastErr)
	})
	if err != nil {
		if lastErr != nil {
			return lastErr
		}
		return err
	}

	log.Printf("Notification sent successfully: %s", title)
	return nil
}

// extractRepoName extracts username/repo from a git URL
// e.g., https://github.com/herpiko/foobar.git -> herpiko/foobar
func extractRepoName(url string) string {
	// Remove .git suffix if present
	url = strings.TrimSuffix(url, ".git")

	// Match github.com/username/repo or similar patterns
	re := regexp.MustCompile(`(?:github\.com|gitlab\.com|bitbucket\.org)[/:]([^/]+/[^/]+)$`)
	matches := re.FindStringSubmatch(url)
	if len(matches) > 1 {
		return matches[1]
	}

	// Fallback: try to get last two path segments
	parts := strings.Split(strings.TrimSuffix(url, "/"), "/")
	if len(parts) >= 2 {
		return parts[len(parts)-2] + "/" + parts[len(parts)-1]
	}

	return url
}

// SendJobNotification sends a job completion notification
func SendJobNotification(webhookURL, jobType, taskUUID, status string, jobInfo JobNotificationInfo) {
	title := fmt.Sprintf("IRGSH %s Job %s", jobType, status)

	// Add emoji based on status
	var emoji string
	switch status {
	case "SUCCESS", "DONE":
		emoji = "✅"
	case "FAILED":
		emoji = "❌"
	}

	// Determine the target as reprepro sees it: <suite>/<component>, e.g.
	// "verbeek/main" or "verbeek-experimental/extras". The experimental split
	// is a separate suite (<dist>-experimental), not a component - the
	// component is what the maintainer submitted with --component.
	suite := jobInfo.Dist
	if jobInfo.IsExperimental {
		if suite == "" {
			suite = "experimental"
		} else {
			suite += "-experimental"
		}
	}
	targetRepo := suite
	if jobInfo.Component != "" {
		if targetRepo == "" {
			targetRepo = jobInfo.Component
		} else {
			targetRepo += "/" + jobInfo.Component
		}
	}

	// Build source info (optional)
	sourceInfo := ""
	if jobInfo.SourceURL != "" {
		repoName := extractRepoName(jobInfo.SourceURL)
		if jobInfo.SourceBranch != "" {
			sourceInfo = fmt.Sprintf("%s (%s)", repoName, jobInfo.SourceBranch)
		} else {
			sourceInfo = repoName
		}
	}

	// Build package info (required, so always present)
	packageInfo := ""
	if jobInfo.PackageURL != "" {
		repoName := extractRepoName(jobInfo.PackageURL)
		if jobInfo.PackageBranch != "" {
			packageInfo = fmt.Sprintf("%s (%s)", repoName, jobInfo.PackageBranch)
		} else {
			packageInfo = repoName
		}
	}

	// Build repo links part
	repoLinks := ""
	if sourceInfo != "" && packageInfo != "" {
		repoLinks = fmt.Sprintf(", %s, %s", sourceInfo, packageInfo)
	} else if sourceInfo != "" {
		repoLinks = fmt.Sprintf(", %s", sourceInfo)
	} else if packageInfo != "" {
		repoLinks = fmt.Sprintf(", %s", packageInfo)
	}

	// Determine component prefix based on job type
	var componentPrefix string
	switch jobType {
	case "Build":
		componentPrefix = "📦 irgsh-builder: "
	case "Repo":
		componentPrefix = "📦 irgsh-repo: "
	case "Import":
		componentPrefix = "📦 irgsh-repo: import "
	default:
		componentPrefix = "📦 "
	}

	// Format: 📦 irgsh-builder: bromo-theme_1.0.0 [verbeek/main] by Herpiko, herpiko/source (branch), herpiko/package (branch) ✅
	targetTag := ""
	if targetRepo != "" {
		targetTag = " [" + strings.TrimSpace(targetRepo+" "+jobInfo.Arch) + "]"
	}
	message := fmt.Sprintf("%s%s_%s%s by %s%s %s",
		componentPrefix,
		jobInfo.PackageName,
		jobInfo.PackageVersion,
		targetTag,
		jobInfo.Maintainer,
		repoLinks,
		emoji,
	)

	// Append log URL on failure
	if status == "FAILED" {
		var logType string
		switch jobType {
		case "Build":
			logType = "build"
		case "Repo":
			logType = "repo"
		case "Import":
			logType = "import"
		}
		if logType != "" {
			logURL := fmt.Sprintf("%s/logs/%s.%s.log", LogBaseURL, taskUUID, logType)
			message = fmt.Sprintf("%s\n%s", message, logURL)
		}
	}

	// Always log the notification message for inspection
	log.Printf("Notification: %s - %s", title, message)

	if err := SendWebhook(webhookURL, title, message); err != nil {
		log.Printf("Failed to send job notification: %v", err)
	}
}
