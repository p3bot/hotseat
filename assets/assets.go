// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package assets holds the project's image files, embedded in the binary.
package assets

import _ "embed"

//go:embed hotseat.svg
var icon string

// Icon is the hotseat icon as an SVG document.
// It has a transparent background and follows prefers-color-scheme.
func Icon() string {
	return icon
}
