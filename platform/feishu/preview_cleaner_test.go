package feishu

import "github.com/chenhg5/cc-connect/core"

var _ core.PreviewCleaner = (*Platform)(nil)
var _ core.PreviewFinishPreference = (*Platform)(nil)
var _ core.PreviewFinishDecider = (*Platform)(nil)
