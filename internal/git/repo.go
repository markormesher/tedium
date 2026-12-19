package git

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/markormesher/tedium/internal/schema"
)

// repos are only ever cloned inside an execution container, so this path doesn't change per-repo
var repoClonePath = "/tedium/repo"

func CloneRepo(job schema.Job, conf schema.TediumConfig) error {
	repo := job.Repo

	slog.Info("cloning repo", "url", repo.CloneURL)

	err := os.MkdirAll(repoClonePath, os.ModePerm)
	if err != nil {
		return fmt.Errorf("error creating repo storage: %v", err)
	}

	_, err = git.PlainClone(repoClonePath, false, &git.CloneOptions{
		URL:  repo.CloneURL,
		Auth: repo.Auth.ToTransportAuth(),
	})
	if err != nil {
		return fmt.Errorf("error cloning repo: %w", err)
	}

	err = fetchAll(repo)
	if err != nil {
		return fmt.Errorf("error running fetch: %w", err)
	}

	return nil
}

// CheckoutWorkBranch checks out the work branch in a repo, creating it if necessary.
func CheckoutWorkBranch(job schema.Job) error {
	realRepo, worktree, err := openRepo()
	if err != nil {
		return err
	}

	// HEAD after a fresh clone is the default branch
	head, err := realRepo.Head()
	if err != nil {
		return fmt.Errorf("error resolving HEAD: %w", err)
	}
	if !head.Name().IsBranch() {
		return fmt.Errorf("expected HEAD to be a branch, got %v", head.Name())
	}

	baseRefName := plumbing.NewRemoteReferenceName("origin", head.Name().Short())
	baseRef, err := realRepo.Reference(baseRefName, true)
	if err != nil {
		return fmt.Errorf("error resolving base ref %s: %w", baseRefName, err)
	}

	workRefName := plumbing.NewBranchReferenceName(job.WorkBranchName)
	workBranchExisted, err := branchExists(realRepo, job.WorkBranchName)
	if err != nil {
		return fmt.Errorf("error checking whether work branch exists: %w", err)
	}

	// create or force-move the work branch to the base tip (no worktree change yet)
	err = realRepo.Storer.SetReference(plumbing.NewHashReference(workRefName, baseRef.Hash()))
	if err != nil {
		return fmt.Errorf("error pointing work branch at base: %w", err)
	}

	slog.Info("checking out work branch for chore", "branch", job.WorkBranchName, "created", !workBranchExisted)

	// create the branch using "force: true" to discard the stale index/worktree and rewrite them for the new commit
	branchRefName := plumbing.NewBranchReferenceName(job.WorkBranchName)
	err = worktree.Checkout(&git.CheckoutOptions{
		Branch: branchRefName,
		Force:  true,
		Create: !workBranchExisted,
	})
	if err != nil {
		return fmt.Errorf("error checking out work branch: %w", err)
	}

	// sanity check: we are at base, so this must be clean
	status, err := worktree.Status()
	if err != nil {
		return fmt.Errorf("error checking repo status: %w", err)
	}
	if !status.IsClean() {
		return fmt.Errorf("repo unclean after checkout; status:\n%s", status.String())
	}

	return nil
}

func CommitIfChanged(job schema.Job, profile schema.PlatformProfile) (bool, error) {
	_, worktree, err := openRepo()
	if err != nil {
		return false, err
	}

	repoStatus, err := worktree.Status()
	if err != nil {
		return false, fmt.Errorf("error checking worktree status: %w", err)
	}

	if repoStatus.IsClean() {
		return false, nil
	}

	slog.Info("committing changes")

	_, err = worktree.Add(".")
	if err != nil {
		return false, fmt.Errorf("error adding changes: %w", err)
	}

	_, err = worktree.Commit(job.Chore.CommitMessage(), &git.CommitOptions{
		All: true,
		Author: &object.Signature{
			Name:  "Tedium",
			Email: profile.Email,
			When:  time.Now(),
		},
	})
	if err != nil {
		return false, fmt.Errorf("error committing changes: %w", err)
	}

	return true, nil
}

func WorkBranchDiffersFromFinalBranch(job schema.Job) (bool, error) {
	realRepo, _, err := openRepo()
	if err != nil {
		return false, err
	}

	finalBranchExists, err := branchExists(realRepo, job.FinalBranchName)
	if err != nil {
		return false, fmt.Errorf("error checking whether final branch exists: %w", err)
	}

	if !finalBranchExists {
		// final branch doesn't exist yet, so we definitely need to push changes
		return true, nil
	}

	// final branch does exist, so check whether it's different to the work branch
	workBranchCommit, err := getLatestCommit(realRepo, job.WorkBranchName)
	if err != nil {
		return false, fmt.Errorf("error getting latest commit on work branch: %w", err)
	}

	finalBranchCommit, err := getLatestCommit(realRepo, job.FinalBranchName)
	if err != nil {
		return false, fmt.Errorf("error getting latest commit on final branch: %w", err)
	}

	hasChanges := workBranchCommit.TreeHash != finalBranchCommit.TreeHash

	return hasChanges, nil
}

func PushWorkBranchToFinalBranch(job schema.Job) error {
	realRepo, _, err := openRepo()
	if err != nil {
		return err
	}

	slog.Info("pushing changes")

	err = realRepo.Push(&git.PushOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec(plumbing.ReferenceName("refs/heads/"+job.WorkBranchName) + ":" + plumbing.ReferenceName("refs/heads/"+job.FinalBranchName)),
		},
		Auth:  job.Repo.Auth.ToTransportAuth(),
		Force: true,
	})
	if err != nil {
		return fmt.Errorf("error pushing changes: %w", err)
	}

	return nil
}

func openRepo() (*git.Repository, *git.Worktree, error) {
	repo, err := git.PlainOpen(repoClonePath)
	if err != nil {
		return nil, nil, fmt.Errorf("error opening repo: %w", err)
	}

	worktree, err := repo.Worktree()
	if err != nil {
		return nil, nil, fmt.Errorf("error accessing repo work tree: %w", err)
	}

	return repo, worktree, nil
}

func fetchAll(repo schema.Repo) error {
	realRepo, _, err := openRepo()
	if err != nil {
		return fmt.Errorf("error opening repo: %w", err)
	}

	origin, err := realRepo.Remote("origin")
	if err != nil {
		return fmt.Errorf("error getting origin remote: %w", err)
	}

	err = origin.Fetch(&git.FetchOptions{
		RefSpecs: []config.RefSpec{
			"+refs/heads/*:refs/remotes/origin/*",
			"+refs/tags/*:refs/tags/*",
		},
		Auth:  repo.Auth.ToTransportAuth(),
		Prune: true,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("error fetching repo refs: %w", err)
	}

	return nil
}

func branchExists(realRepo *git.Repository, branchName string) (bool, error) {
	branchRefName := plumbing.NewBranchReferenceName(branchName)
	branchExists := false
	branches, err := realRepo.Branches()
	if err != nil {
		return false, fmt.Errorf("error listing repo branches: %w", err)
	}
	err = branches.ForEach(func(ref *plumbing.Reference) error {
		if ref.Name() == branchRefName {
			branchExists = true
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("error iterating branches: %w", err)
	}

	return branchExists, nil
}

func getLatestCommit(realRepo *git.Repository, branchName string) (*object.Commit, error) {
	branchRef, err := realRepo.Reference(plumbing.ReferenceName("refs/heads/"+branchName), true)
	if err != nil {
		return nil, fmt.Errorf("error getting branch reference: %w", err)
	}

	commit, err := realRepo.CommitObject(branchRef.Hash())
	if err != nil {
		return nil, fmt.Errorf("error getting latest commit: %w", err)
	}

	return commit, nil
}
