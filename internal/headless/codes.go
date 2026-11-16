// Package headless holds the documented contract of `plasticturtle vm`: its
// error codes, its config schema and its key rules. The verbs themselves live
// in cmd/plasticturtle; this package is the one place later verbs extend.
//
// doc/headless-contract.md is the human statement of the same contract, and a
// unit test keeps its code table equal to Codes.
package headless

import (
	"errors"
	"fmt"
)

// ContractVersion is bumped on any incompatible change to the documented
// contract. `vm version` reports it.
const ContractVersion = 1

// Code is a stable snake_case error code. Callers branch on it, so a code is
// never renamed or repurposed; a new failure gets a new code.
type Code string

const (
	CodeUsage                  Code = "usage"
	CodeInvalidArgument        Code = "invalid_argument"
	CodeInvalidConfig          Code = "invalid_config"
	CodeUnknownKey             Code = "unknown_key"
	CodeAlreadyExists          Code = "already_exists"
	CodeAlreadyRunning         Code = "already_running"
	CodeNotRunning             Code = "not_running"
	CodeBusy                   Code = "busy"
	CodeImageNotFound          Code = "image_not_found"
	CodeImageInUse             Code = "image_in_use"
	CodeFirewallUnavailable    Code = "firewall_unavailable"
	CodeFirewallRefused        Code = "firewall_refused"
	CodeVMLimit                Code = "vm_limit"
	CodeBootFailed             Code = "boot_failed"
	CodeTartFailed             Code = "tart_failed"
	CodeReversePortUnavailable Code = "reverse_port_unavailable"
	CodeGuestUnreachable       Code = "guest_unreachable"
	CodeEnvRefused             Code = "env_refused"
	CodeArgumentTooLarge       Code = "argument_too_large"
	CodeWorkdirNotFound        Code = "workdir_not_found"
	CodeTransportLost          Code = "transport_lost"
	CodeInternal               Code = "internal"
)

// Codes is every code the contract defines, in the order the contract
// document lists them.
func Codes() []Code {
	return []Code{
		CodeUsage, CodeInvalidArgument, CodeInvalidConfig, CodeUnknownKey,
		CodeAlreadyExists, CodeAlreadyRunning, CodeNotRunning, CodeBusy,
		CodeImageNotFound, CodeImageInUse, CodeFirewallUnavailable,
		CodeFirewallRefused, CodeVMLimit, CodeBootFailed, CodeTartFailed,
		CodeReversePortUnavailable, CodeGuestUnreachable, CodeEnvRefused, CodeArgumentTooLarge,
		CodeWorkdirNotFound, CodeTransportLost, CodeInternal,
	}
}

// Error is a failure carrying its contract code.
type Error struct {
	Code    Code
	Message string
}

func (e *Error) Error() string { return e.Message }

// Errorf returns an *Error with a formatted message.
func Errorf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// CodeOf returns the code err carries, or CodeInternal for an error that was
// never classified: an unexpected failure is pt's bug, not the caller's.
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return CodeInternal
}

// MaxCommandBytes is the longest command string `vm exec` sends: the workdir
// wrapper plus the quoted argv. Anything longer is refused with
// argument_too_large before dialing, because the guest's sshd answers an
// over-long exec request by dropping the connection, not with an error.
//
// OpenSSH's packet cap is 256 KiB; the spike (S3c) measured 262,080 bytes
// arriving and 262,144 resetting through the OpenSSH client. 1 KiB below the
// cap leaves room for the request's framing. doc/headless-contract.md records
// the ceiling measured with this Go client.
const MaxCommandBytes = 256*1024 - 1024
