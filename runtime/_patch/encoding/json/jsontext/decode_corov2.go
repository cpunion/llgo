//go:build goexperiment.jsonv2 && llgo_coro_v2 && go1.27 && !go1.28

package jsontext

import (
	"io"

	"encoding/json/internal/jsonflags"
	"encoding/json/internal/jsonwire"
)

// TryReadValueFast attempts to consume a simple buffered primitive JSON value
// (unescaped string, non-negative integer number, null, true, or false) without
// entering the async fetch path or allocating a coroutine result slot.
// Because only verbatim simple values succeed, the caller's ValueFlags are
// guaranteed to remain zero (verbatim).
//
// If ok is false, the decoder state is completely unmodified and the caller
// must fall back to ReadValue(flags).
func (d *decoderState) TryReadValueFast() (Value, bool) {
	pos := d.peekPos
	var next Kind
	if pos != 0 {
		if pos < 0 || d.peekErr != nil {
			return nil, false
		}
		next = Kind(d.buf[pos]).normalize()
	} else {
		pos = d.prevEnd
		pos += jsonwire.ConsumeWhitespace(d.buf[pos:])
		if d.needMore(pos) {
			return nil, false
		}
		var delim byte
		if c := d.buf[pos]; c == ':' || c == ',' {
			delim = c
			pos++
			pos += jsonwire.ConsumeWhitespace(d.buf[pos:])
			if d.needMore(pos) {
				return nil, false
			}
		}
		next = Kind(d.buf[pos]).normalize()
		if d.Tokens.needDelim(next) != delim {
			return nil, false
		}
	}

	var n int
	switch next {
	case '"':
		n = jsonwire.ConsumeSimpleString(d.buf[pos:])
		if n == 0 || !d.Tokens.Last.isValidNamespace() {
			return nil, false
		}
		if d.Tokens.Last.NeedObjectName() {
			if !d.Flags.Get(jsonflags.AllowDuplicateNames) && d.Tokens.Last.isActiveNamespace() {
				if !d.Namespaces.Last().insertQuoted(d.buf[pos:pos+n], true) {
					return nil, false
				}
			}
			d.Names.ReplaceLastQuotedOffset(pos)
		}
		d.Tokens.Last.Increment()
	case '0':
		n = jsonwire.ConsumeSimpleNumber(d.buf[pos:])
		if n == 0 || (d.rd != nil && d.needMore(pos+n)) {
			return nil, false
		}
		if d.Tokens.Last.NeedObjectName() || !d.Tokens.Last.isValidNamespace() {
			return nil, false
		}
		d.Tokens.Last.Increment()
	case 'n':
		n = jsonwire.ConsumeNull(d.buf[pos:])
		if n == 0 || d.Tokens.Last.NeedObjectName() || !d.Tokens.Last.isValidNamespace() {
			return nil, false
		}
		d.Tokens.Last.Increment()
	case 't':
		n = jsonwire.ConsumeTrue(d.buf[pos:])
		if n == 0 || d.Tokens.Last.NeedObjectName() || !d.Tokens.Last.isValidNamespace() {
			return nil, false
		}
		d.Tokens.Last.Increment()
	case 'f':
		n = jsonwire.ConsumeFalse(d.buf[pos:])
		if n == 0 || d.Tokens.Last.NeedObjectName() || !d.Tokens.Last.isValidNamespace() {
			return nil, false
		}
		d.Tokens.Last.Increment()
	default:
		return nil, false
	}

	if d.peekPos != 0 {
		d.peekPos = 0
	} else {
		d.invalidatePreviousRead()
	}
	d.prevStart = pos
	d.prevEnd = pos + n
	return d.buf[pos : pos+n : pos+n], true
}

func (d *decoderState) ReadValue(flags *jsonwire.ValueFlags) (Value, error) {
	if val, ok := d.TryReadValueFast(); ok {
		return val, nil
	}

	// Determine the next kind.
	var err error
	var next Kind
	pos := d.peekPos
	if pos != 0 {
		// Use cached peek result.
		if d.peekErr != nil {
			err := d.peekErr
			d.peekPos, d.peekErr = 0, nil // possibly a transient I/O error
			return nil, err
		}
		next = Kind(d.buf[pos]).normalize()
		d.peekPos = 0 // reset cache
	} else {
		d.invalidatePreviousRead()
		pos = d.prevEnd

		// Consume leading whitespace.
		pos += jsonwire.ConsumeWhitespace(d.buf[pos:])
		if d.needMore(pos) {
			if pos, err = d.consumeWhitespace(pos); err != nil {
				if err == io.ErrUnexpectedEOF && d.Tokens.Depth() == 1 {
					err = io.EOF // EOF possibly if no Tokens present after top-level value
				}
				return nil, wrapSyntacticError(d, err, pos, 0)
			}
		}

		// Consume colon or comma.
		var delim byte
		if c := d.buf[pos]; c == ':' || c == ',' {
			delim = c
			pos += 1
			pos += jsonwire.ConsumeWhitespace(d.buf[pos:])
			if d.needMore(pos) {
				if pos, err = d.consumeWhitespace(pos); err != nil {
					err = wrapSyntacticError(d, err, pos, 0)
					return nil, d.checkDelimBeforeIOError(delim, err)
				}
			}
		}
		next = Kind(d.buf[pos]).normalize()
		if d.Tokens.needDelim(next) != delim {
			return nil, d.checkDelim(delim, next)
		}
	}

	// Handle the next value.
	oldAbsPos := d.baseOffset + int64(pos)
	pos, err = d.consumeValue(flags, pos, d.Tokens.Depth())
	newAbsPos := d.baseOffset + int64(pos)
	n := int(newAbsPos - oldAbsPos)
	if err != nil {
		return nil, wrapSyntacticError(d, err, pos, +1)
	}
	switch next {
	case 'n', 't', 'f':
		err = d.Tokens.appendLiteral()
	case '"':
		if d.Tokens.Last.NeedObjectName() {
			if !d.Flags.Get(jsonflags.AllowDuplicateNames) {
				if !d.Tokens.Last.isValidNamespace() {
					err = errInvalidNamespace
					break
				}
				if d.Tokens.Last.isActiveNamespace() && !d.Namespaces.Last().insertQuoted(d.buf[pos-n:pos], flags.IsVerbatim()) {
					err = wrapWithObjectName(ErrDuplicateName, d.buf[pos-n:pos])
					break
				}
			}
			d.Names.ReplaceLastQuotedOffset(pos - n) // only replace if insertQuoted succeeds
		}
		err = d.Tokens.appendString()
	case '0':
		err = d.Tokens.appendNumber()
	case '{':
		if err = d.Tokens.pushObject(); err != nil {
			break
		}
		if err = d.Tokens.popObject(); err != nil {
			panic("BUG: popObject should never fail immediately after pushObject: " + err.Error())
		}
	case '[':
		if err = d.Tokens.pushArray(); err != nil {
			break
		}
		if err = d.Tokens.popArray(); err != nil {
			panic("BUG: popArray should never fail immediately after pushArray: " + err.Error())
		}
	}
	if err != nil {
		return nil, wrapSyntacticError(d, err, pos-n, +1) // report position at start of value
	}
	d.prevEnd = pos
	d.prevStart = pos - n
	return d.buf[pos-n : pos : pos], nil
}
