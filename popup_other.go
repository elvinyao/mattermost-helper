//go:build !(windows && desktop)

package main

import "mattermost-helper/internal/web"

type externalWindowOpener struct{}

func newReusableWindowOpener(_ string, _ func(bool)) reusableWindowOpener {
	return externalWindowOpener{}
}

func (externalWindowOpener) Open(rawURL string) error {
	return web.OpenExternalURL(rawURL)
}

func (externalWindowOpener) ForceClose() error {
	return nil
}

func (externalWindowOpener) IsOpen() bool {
	return false
}

func (externalWindowOpener) Close() {}
