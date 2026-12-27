// Copyright (c) 2022-2024 The authors (see the AUTHORS file)
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package events

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
)

// What a filter is refused with.
const (
	ErrDialect           = utils.ConstError("unknown dialect of a filter")
	ErrTopicExpression   = utils.ConstError("invalid topic expression")
	ErrTopicNotSupported = utils.ConstError("no event has such a topic")
	ErrContentExpression = utils.ConstError("invalid message content expression")
)

// The dialects of a filter: two for topics, ONVIF Core section 9.6.3, and one for the
// content of messages, section 9.4.4.
const (
	DialectConcrete    = "http://docs.oasis-open.org/wsn/t-1/TopicExpression/Concrete"
	DialectConcreteSet = "http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet"
	DialectItemFilter  = "http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter"
)

const (
	topicPrefix = "tns1:" // of ns.Topics, in the Path of a Topic
	blanks      = " \t\r\n"

	// maxNesting bounds the parentheses and the brackets that are open at once in a
	// content expression, and so the stack that it takes to read and to try it.
	maxNesting = 32

	// What a filter holds for as long as its subscription lives is bounded over all its
	// content expressions together: by the bytes of their text, and by their operands,
	// each a test, a not or a parenthesis. A real filter has a hundred bytes or so, and
	// two or three operands.
	maxContentLen = 4096
	maxOperands   = 128
)

// Filter tells which events a subscription is for. It never changes once made.
type Filter struct {
	byTopic  bool     // it has expressions on topics, and lets through these alone:
	topics   []string // those of every expression, which may be none
	contents []test[*Event]
}

// test tells whether a value passes.
type test[T any] func(T) bool

// ParseFilter reads a filter. The topics offered are all those that events may have.
//
// Every error wraps one of the sentinels of this package. A filter over a limit, of
// camera.FilterSpec or of this package, is an invalid expression, of the sort that has too
// much.
func ParseFilter(spec camera.FilterSpec, offered []Topic) (*Filter, error) {
	for _, e := range spec.Topics {
		if e.Dialect != DialectConcrete && e.Dialect != DialectConcreteSet {
			return nil, fmt.Errorf("%w: %s for a topic: want %s or %s", ErrDialect, quote(e.Dialect), DialectConcrete, DialectConcreteSet)
		}
	}
	for _, e := range spec.Contents {
		if e.Dialect != DialectItemFilter {
			return nil, fmt.Errorf("%w: %s for a message content: want %s", ErrDialect, quote(e.Dialect), DialectItemFilter)
		}
	}
	if err := (camera.FilterSpec{Topics: spec.Topics}).Check(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTopicExpression, err)
	}
	if err := spec.Check(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrContentExpression, err)
	}

	f := &Filter{byTopic: len(spec.Topics) > 0}
	for i, e := range spec.Topics {
		matches, err := readTopics(e)
		if err != nil {
			return nil, err
		}
		var all []string
		for _, topic := range offered {
			if matches(topic.Path) {
				all = append(all, topic.Path)
			}
		}
		// Each expression is judged alone, and one topic that is offered is enough: a client
		// may ask for what other cameras have too.
		if len(all) == 0 {
			return nil, fmt.Errorf("%w: %s", ErrTopicNotSupported, quote(e.Text))
		}
		if i > 0 { // what an earlier one has left out stays out, be there nothing left
			all = slices.DeleteFunc(all, func(topic string) bool { return !slices.Contains(f.topics, topic) })
		}
		f.topics = all
	}
	contents, err := readContents(spec.Contents)
	if err != nil {
		return nil, err
	}
	f.contents = contents
	return f, nil
}

// Match tells whether the filter lets an event through: every one of its expressions, on
// topics and on contents alike, is true of it. WS-BaseNotification 1.3 section 4.2 has it
// so: no notification "if any of the filter expressions evaluates to false". What is or
// is within one expression, as the bar between topics. A nil Filter matches all.
func (f *Filter) Match(e *Event) bool {
	if f == nil {
		return true
	}
	if f.byTopic && !slices.Contains(f.topics, e.Topic) {
		return false
	}
	return passesAll(f.contents, e)
}

func passesAll[T any](tests []test[T], value T) bool {
	return !slices.ContainsFunc(tests, func(passes test[T]) bool { return !passes(value) })
}

func passesOne[T any](tests []test[T], value T) bool {
	return slices.ContainsFunc(tests, func(passes test[T]) bool { return passes(value) })
}

// readTopics reads an expression on topics, ONVIF Core section 9.6.3: a path in the
// dialect Concrete, and in ConcreteSet several, each with the sub-tree under it or not.
func readTopics(e camera.Expression) (test[string], error) {
	paths := []string{e.Text}
	if e.Dialect == DialectConcreteSet {
		paths = strings.Split(e.Text, "|")
	}
	var all []test[string]
	for _, path := range paths {
		path = strings.Trim(path, blanks)
		subtree := false
		if e.Dialect == DialectConcreteSet {
			path, subtree = strings.CutSuffix(path, "//.")
		}
		node, ours, err := readPath(path, e.Prefixes)
		if err != nil {
			return nil, err
		}
		if ours {
			all = append(all, func(topic string) bool {
				under, ok := strings.CutPrefix(topic, node)
				return ok && (under == "" || subtree && under[0] == '/')
			})
		}
	}
	return func(topic string) bool { return passesOne(all, topic) }, nil
}

// readPath reads the path of a topic, and writes it as our topics are. It is not ours
// when it is well formed, and has a name of another namespace: some other device may
// have added its topics to those of ONVIF (section 9.6.1), and none of them is here.
func readPath(path string, prefixes map[string]string) (node string, ours bool, err error) {
	names := strings.Split(path, "/")
	ours = true
	for i, name := range names {
		prefix, local, prefixed := strings.Cut(name, ":")
		if !prefixed {
			local = name
		}
		switch namespace, declared := prefixes[prefix]; {
		case !isName(local) || prefixed && !isName(prefix):
			return "", false, fmt.Errorf("%w: the name %s in a path: want names joined by '/'", ErrTopicExpression, quote(name))
		case prefixed && !declared:
			return "", false, fmt.Errorf("%w: the prefix of %s is not declared", ErrTopicExpression, quote(name))
		case !prefixed && i == 0:
			return "", false, fmt.Errorf("%w: %s has no prefix: want that of a topic namespace", ErrTopicExpression, quote(name))
		case prefixed && namespace != ns.Topics:
			ours = false
		}
		names[i] = local
	}
	return topicPrefix + strings.Join(names, "/"), ours, nil
}

// readContents reads the expressions on the content of a message, ONVIF Core section
// 9.4.4, within the limits of all of them together.
func readContents(all []camera.Expression) ([]test[*Event], error) {
	size := 0
	for _, e := range all {
		size += len(e.Text)
	}
	if size > maxContentLen {
		return nil, fmt.Errorf("%w: %w: %d bytes: want at most %d for all those of a filter together",
			ErrContentExpression, camera.ErrBadSetting, size, maxContentLen)
	}
	var tests []test[*Event]
	operands := 0
	for _, e := range all {
		p := &parser{rest: e.Text, prefixes: e.Prefixes, operands: operands}
		p.next()
		tests = append(tests, expression(p, p.items))
		if p.token != "" {
			p.fail("'and', 'or' or the end")
		}
		if p.err != nil {
			return nil, p.err
		}
		operands = p.operands
	}
	return tests, nil
}

// parser reads a subset of XPath 1.0, token by token. The first error ends the text, so
// that whoever reads on finds nothing more, and stays the one reported: what is read
// from then on is of no use.
type parser struct {
	token    string // the present one, at the start of rest; empty at the end
	rest     string
	prefixes map[string]string
	open     int // parentheses and brackets
	operands int // read so far, those of the expressions before this one included
	err      error
}

func (p *parser) fail(wanted string) {
	if p.err == nil {
		where := "at the end"
		if p.rest != "" {
			where = "at " + quote(p.rest)
		}
		p.err = fmt.Errorf("%w: want %s %s", ErrContentExpression, wanted, where)
	}
	p.token, p.rest = "", ""
}

func (p *parser) next() {
	p.rest = strings.TrimLeft(p.rest[len(p.token):], blanks)
	p.token = firstToken(p.rest)
}

// firstToken is the longest token that a text starts with, as XPath 1.0 section 3.7
// cuts them. What starts none that we know is one of a character, which nobody wants.
func firstToken(text string) string {
	if text == "" {
		return ""
	}
	if mark := text[0]; mark == '"' || mark == '\'' {
		if end := strings.IndexByte(text[1:], mark); end >= 0 {
			return text[:end+2]
		}
	}
	if strings.HasPrefix(text, "//") {
		return "//"
	}
	if n := nameLen(text); n > 0 {
		if strings.HasPrefix(text[n:], ":") {
			if local := nameLen(text[n+1:]); local > 0 {
				n += 1 + local
			}
		}
		return text[:n]
	}
	_, size := utf8.DecodeRuneInString(text)
	return text[:size]
}

// take goes past a token, if it is the present one.
func (p *parser) take(token string) bool {
	if p.token != token {
		return false
	}
	p.next()
	return true
}

func (p *parser) want(token string) {
	if !p.take(token) {
		p.fail("'" + token + "'")
	}
}

// enter goes past the opening of a pair, and leave past its end.
func (p *parser) enter(token string) {
	if p.open++; p.open > maxNesting && p.token == token {
		p.fail(fmt.Sprintf("at most %d parentheses and brackets within one another", maxNesting))
		return
	}
	p.want(token)
}

func (p *parser) leave(token string) {
	p.open--
	p.want(token)
}

// expression reads rules 1 and 6 of the grammar, which are the same but for what a test
// is of: an event, or in brackets an item. One reads the tests that hold no other.
func expression[T any](p *parser, one func() test[T]) test[T] {
	var either []test[T]
	for {
		all := []test[T]{operand(p, one)}
		for p.take("and") { // which binds tighter than or
			all = append(all, operand(p, one))
		}
		either = append(either, func(value T) bool { return passesAll(all, value) })
		if !p.take("or") {
			return func(value T) bool { return passesOne(either, value) }
		}
	}
}

func operand[T any](p *parser, one func() test[T]) test[T] {
	if p.operands++; p.operands > maxOperands && p.err == nil {
		p.err = fmt.Errorf("%w: %w: want at most %d tests, nots and parentheses for all those of a filter together",
			ErrContentExpression, camera.ErrBadSetting, maxOperands)
		p.token, p.rest = "", "" // as fail does
	}
	negated := p.take("not")
	if !negated && p.token != "(" {
		return one()
	}
	p.enter("(")
	inner := expression(p, one)
	p.leave(")")
	if negated {
		return func(value T) bool { return !inner(value) }
	}
	return inner
}

// items reads boolean(//tt:SimpleItem[…]), rules 2 to 5: there is an item that passes
// the test in the brackets.
func (p *parser) items() test[*Event] {
	p.want("boolean")
	p.enter("(")
	p.want("//")
	prefix, name, prefixed := strings.Cut(p.token, ":")
	if !prefixed {
		name = p.token
	}
	if name != "SimpleItem" && name != "ElementItem" || prefixed && p.prefixes[prefix] != ns.Schema {
		p.fail("SimpleItem or ElementItem, with no prefix or that of the ONVIF schema")
	}
	p.next()
	p.enter("[")
	passes := expression(p, p.attribute)
	p.leave("]")
	p.leave(")")
	if name == "ElementItem" {
		return func(*Event) bool { return false } // our events have none
	}
	return func(e *Event) bool {
		return slices.ContainsFunc(e.Source, passes) || slices.ContainsFunc(e.Data, passes)
	}
}

// attribute reads @Name="…" or @Value="…", rules 7 and 8.
func (p *parser) attribute() test[Item] {
	p.want("@")
	name := p.token
	if name != "Name" && name != "Value" {
		p.fail("Name or Value")
	}
	p.next()
	p.want("=")
	// A quote that nothing ends is a token of one character.
	if len(p.token) < 2 || p.token[0] != '"' && p.token[0] != '\'' {
		p.fail(`a string between " or '`)
		return nil
	}
	// A piece of a string keeps the whole of it, which here may be a whole request.
	text := strings.Clone(p.token[1 : len(p.token)-1])
	p.next()
	if name == "Name" {
		return func(i Item) bool { return i.Name == text }
	}
	return func(i Item) bool { return i.Value == text }
}

// isName tells whether all of s is a name without prefix.
func isName(s string) bool { return s != "" && nameLen(s) == len(s) }

// nameLen is the length of the name without prefix that text starts with, an NCName of
// Namespaces in XML section 3, or 0. Its letters are those of Unicode, which is close
// to what XML lists: no name of ours is at the difference.
func nameLen(text string) int {
	for i, r := range text {
		first := r == '_' || unicode.IsLetter(r)
		if !first && (i == 0 || r != '-' && r != '.' && r != '·' && !unicode.IsDigit(r) && !unicode.IsMark(r)) {
			return i
		}
	}
	return len(text)
}

// quote is what an error quotes of a client's text, which has any length.
func quote(s string) string { return fmt.Sprintf("%.64q", s) }
