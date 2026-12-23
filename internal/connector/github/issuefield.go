package github

type pullRequestRepo struct {
	Owner string
	Name  string
}

func pullRequestRepoFromName(name string) (pullRequestRepo, bool) {
	owner, repo, ok := splitRepositoryName(name)
	if !ok {
		return pullRequestRepo{}, false
	}
	return pullRequestRepo{Owner: owner, Name: repo}, true
}
