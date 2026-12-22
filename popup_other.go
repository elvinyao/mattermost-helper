//go:build !(windows && desktop)

package main

import "mattermost-helper/internal/web"

type externalWindowOpener struct{}

func newReusableWindowOpener(_ string) reusableWindowOpener {
	return externalWindowOpener{}
}

func (externalWindowOpener) Open(rawURL string) error {
	return web.OpenExternalURL(rawURL)
}

func (externalWindowOpener) Close() {}
