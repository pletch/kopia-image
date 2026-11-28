package cli

import (
	"context"
	"io"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/passwordpersist"
)

// commandImagePassword prints the saved password of the repository
// connection, for Kopia-Image to hand to a kopia it starts as administrator
// through --password-pipe: when another account approves the administrator
// prompt, that kopia runs as that account and cannot read this one's saved
// password. It prints only what this account can already read, and never
// asks for the password.
type commandImagePassword struct {
	svc advancedAppServices
	out textOutput
}

func (c *commandImagePassword) setup(svc advancedAppServices, parent commandParent) {
	cmd := parent.Command("password", "Print the saved repository password, for Kopia-Image.").Hidden()
	cmd.Action(svc.noRepositoryAction(c.run))

	c.svc = svc
	c.out.setup(svc)
}

func (c *commandImagePassword) run(ctx context.Context) error {
	pass, err := c.svc.passwordPersistenceStrategy().GetPassword(ctx, c.svc.repositoryConfigFileName())
	if errors.Is(err, passwordpersist.ErrPasswordNotFound) {
		return errors.New("the repository password is not saved for this account")
	}

	if err != nil {
		return errors.Wrap(err, "unable to read the saved repository password")
	}

	_, err = io.WriteString(c.out.stdout(), pass)

	return errors.Wrap(err, "unable to print the password")
}
