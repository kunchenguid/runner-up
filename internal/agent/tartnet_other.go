//go:build !darwin

package agent

import (
	"context"
	"errors"
)

func startTartNetwork(context.Context) (*tartNetwork, error) {
	return nil, errors.New("isolated Tart networking requires macOS")
}
