package client

import (
	"errors"
	"net/http"

	"github.com/openziti/llm-gateway/gateway"
	"github.com/openziti/zrok/v2/environment"
	"github.com/openziti/zrok/v2/rest_client_zrok/share"
)

// zrokOps is what the connection asks of zrok.
type zrokOps interface {
	enabled() (bool, error)
	newAccess(shareToken string) (zrokAccess, error)
	deleteAccess(accessToken, shareToken string) error
}

type zrokAccess interface {
	HTTPClient() *http.Client
	Token() string
	ShareToken() string
	Close() error
}

type gatewayZrokOps struct{}

func (gatewayZrokOps) enabled() (bool, error) {
	root, err := environment.LoadRoot()
	if err != nil {
		return false, err
	}
	return root.IsEnabled(), nil
}

func (gatewayZrokOps) newAccess(shareToken string) (zrokAccess, error) {
	access, err := gateway.NewAccess("hub", shareToken)
	if err != nil {
		return nil, err
	}
	return access, nil
}

func (gatewayZrokOps) deleteAccess(accessToken, shareToken string) error {
	return gateway.DeleteAccess(accessToken, shareToken)
}

// accessIsGone recognizes zrok's answer for an access it does not have. zrok
// also gives it when its own lookup fails, which now and then leaves one
// behind.
func accessIsGone(err error) bool {
	var notFound *share.UnaccessNotFound
	return errors.As(err, &notFound)
}

// accessRefusal names the state for an access zrok would not create. anything
// but its two refusals is still worth waiting on.
func accessRefusal(err error) State {
	var notFound *share.AccessNotFound
	var unauthorized *share.AccessUnauthorized
	switch {
	case errors.As(err, &notFound):
		return ShareNotFound
	case errors.As(err, &unauthorized):
		return NotGranted
	default:
		return Connecting
	}
}
