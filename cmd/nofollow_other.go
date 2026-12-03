//go:build !unix

package cmd

// openNoFollow is 0 where there is no O_NOFOLLOW; callers still check the opened file's mode.
const openNoFollow = 0

// openNonBlock is 0 where there is no O_NONBLOCK.
const openNonBlock = 0
