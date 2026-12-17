package client

import (
	"errors"
	"fmt"

	httptransport "github.com/go-openapi/runtime/client"
	"github.com/openziti/zrok/v2/environment"
	"github.com/openziti/zrok/v2/environment/env_core"
	zrokEnvironment "github.com/openziti/zrok/v2/rest_client_zrok/environment"
	"github.com/openziti/zrok/v2/util"
)

// enableZrok does what zrok's own enable command does, with the calls it makes:
// the sdk's own enable expects an environment that already holds the account's
// token. a service of one's own goes into zrok's config first, as its config
// command would put it there, and comes out again if enabling fails.
func enableZrok(accountToken, service string) (err error) {
	root, err := environment.LoadRoot()
	if err != nil {
		return err
	}
	if root.IsEnabled() {
		return errors.New("this machine is already enabled with zrok")
	}
	if service != "" {
		before := env_core.Config{}
		if root.Config() != nil {
			before = *root.Config()
		}
		with := before
		with.ApiEndpoint = service
		if err := root.SetConfig(&with); err != nil {
			return err
		}
		defer func() {
			if err != nil {
				err = errors.Join(err, root.SetConfig(&before))
			}
		}()
	}
	address, from := root.ApiEndpoint()
	if service != "" && address != service {
		return fmt.Errorf("%s names another zrok service, '%s'", from, address)
	}

	hostName, hostDetail, userName, err := util.GetHostDetails()
	if err != nil {
		return err
	}
	request := zrokEnvironment.NewEnableParams()
	request.Body.Host, request.Body.Description = util.FormatHostDetailsWithUser(userName, hostName, hostDetail, "<user>@<hostname>")
	zrok, err := root.Client()
	if err != nil {
		return err
	}
	enabled, err := zrok.Environment.Enable(request, httptransport.APIKeyAuth("X-TOKEN", "header", accountToken))
	if err != nil {
		return err
	}
	if err := root.SetEnvironment(&env_core.Environment{
		AccountToken: accountToken,
		ZitiIdentity: enabled.Payload.Identity,
		ApiEndpoint:  address,
	}); err != nil {
		return err
	}
	return root.SaveZitiIdentityNamed(root.EnvironmentIdentityName(), enabled.Payload.Cfg)
}

// accountRefused recognizes zrok's answer to an account token it will not
// enable a machine with. an account at its limit gets the same one.
func accountRefused(err error) bool {
	var unauthorized *zrokEnvironment.EnableUnauthorized
	return errors.As(err, &unauthorized)
}
