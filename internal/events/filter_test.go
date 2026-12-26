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

package events_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/events"
)

// The dialects and the namespaces as ONVIF Core writes them, sections 9.4.4 and 9.6.3.
const (
	concrete    = "http://docs.oasis-open.org/wsn/t-1/TopicExpression/Concrete"
	concreteSet = "http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet"
	itemFilter  = "http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter"

	topicSpace  = "http://www.onvif.org/ver10/topics"
	schemaSpace = "http://www.onvif.org/ver10/schema"
)

// A client chooses its prefixes: o stands for the topics too, and tns1 of another
// scope for something else.
var prefixes = map[string]string{
	"tns1": topicSpace, "o": topicSpace, "tt": schemaSpace, "s": schemaSpace, "acme": "urn:acme",
}

// offer has the topics of the examples, and some to tell a node from its neighbours.
var offer = []events.Topic{
	{Path: "tns1:VideoSource/MotionAlarm"},
	{Path: "tns1:RuleEngine/LineDetector/Crossed"},
	{Path: "tns1:RuleEngine/FieldDetector/ObjectsInside"},
	{Path: "tns1:RuleEngineering/Done"},
	{Path: "tns1:VideoAnalytics"},
	{Path: "tns1:VideoAnalytics/Motion"},
}

func topicFilter(dialect string, texts ...string) camera.FilterSpec {
	var spec camera.FilterSpec
	for _, text := range texts {
		spec.Topics = append(spec.Topics, camera.Expression{Dialect: dialect, Text: text, Prefixes: prefixes})
	}
	return spec
}

func contentFilter(texts ...string) camera.FilterSpec {
	var spec camera.FilterSpec
	for _, text := range texts {
		spec.Contents = append(spec.Contents, camera.Expression{Dialect: itemFilter, Text: text, Prefixes: prefixes})
	}
	return spec
}

func parseFilter(t testing.TB, spec camera.FilterSpec, offered []events.Topic) *events.Filter {
	t.Helper()
	filter, err := events.ParseFilter(spec, offered)
	if err != nil {
		t.Fatal(err)
	}
	return filter
}

func TestFilter_Topics(t *testing.T) {
	const (
		motion, crossed, inside = "VideoSource/MotionAlarm", "RuleEngine/LineDetector/Crossed", "RuleEngine/FieldDetector/ObjectsInside"
		analytics, analysed     = "VideoAnalytics", "VideoAnalytics/Motion"
	)
	for _, tc := range []struct {
		name, dialect string
		texts         []string
		want          []string // of the topics offered, without their prefix
	}{
		// The examples of ONVIF Core section 9.6.3, with the blanks around them.
		{"a sub-tree", concreteSet, []string{"tns1:RuleEngine/FieldDetector//."}, []string{inside}},
		{"a parent", concreteSet, []string{"\n        tns1:VideoAnalytics//.\n   "}, []string{analytics, analysed}},
		{"either parent", concreteSet, []string{"\n  tns1:VideoAnalytics//.|tns1:RuleEngine//.\n"},
			[]string{crossed, inside, analytics, analysed}},
		{"either detector", concreteSet, []string{"tns1:RuleEngine/FieldDetector//.|tns1:RuleEngine/LineDetector//."},
			[]string{crossed, inside}},

		{"a path", concrete, []string{"tns1:VideoSource/MotionAlarm"}, []string{motion}},
		{"a path in the set", concreteSet, []string{"tns1:VideoSource/MotionAlarm"}, []string{motion}},
		{"a sub-tree of one topic", concreteSet, []string{"tns1:VideoSource/MotionAlarm//."}, []string{motion}},
		{"a topic, and not what is under it", concrete, []string{"tns1:VideoAnalytics"}, []string{analytics}},
		{"blanks around the bar", concreteSet, []string{"tns1:VideoAnalytics \t|\r\n tns1:VideoSource//."},
			[]string{motion, analytics}},
		{"one of the two is not offered", concreteSet, []string{"tns1:PTZController//.|tns1:RuleEngine//."},
			[]string{crossed, inside}},
		{"one of the two is of another namespace", concreteSet, []string{"acme:RuleEngine//.|tns1:VideoSource//."},
			[]string{motion}},
		// An event has to pass every expression: none widens what another lets through.
		{"two expressions, that overlap", concreteSet,
			[]string{"tns1:VideoSource//.|tns1:RuleEngine/LineDetector//.", "tns1:VideoAnalytics//.|tns1:RuleEngine//."},
			[]string{crossed}},
		{"two expressions, one within the other", concreteSet, []string{"tns1:RuleEngine/FieldDetector//.", "tns1:RuleEngine//."},
			[]string{inside}},
		{"two expressions, of no topic in common", concreteSet, []string{"tns1:VideoSource//.", "tns1:RuleEngine//."}, nil},
		{"two expressions, of no topic in common, and one more", concreteSet,
			[]string{"tns1:VideoSource//.", "tns1:RuleEngine//.", "tns1:VideoSource//."}, nil},
		{"another prefix for the topics", concrete, []string{"o:VideoSource/MotionAlarm"}, []string{motion}},
		{"a prefix on each name", concrete, []string{"tns1:RuleEngine/o:LineDetector/tns1:Crossed"}, []string{crossed}},
		{"no topic", concrete, nil, []string{motion, crossed, inside, "RuleEngineering/Done", analytics, analysed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := parseFilter(t, topicFilter(tc.dialect, tc.texts...), offer)
			var got []string
			for _, topic := range offer {
				if filter.Match(&events.Event{Topic: topic.Path}) {
					got = append(got, strings.TrimPrefix(topic.Path, "tns1:"))
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("it lets through %q, want %q", got, tc.want)
			}
		})
	}
}

// Each expression is judged alone: one that nothing offered matches is refused, whatever
// the others match.
func TestParseFilter_NotOfferedInAnyPlace(t *testing.T) {
	const good, other = "tns1:VideoSource//.", "tns1:PTZController//."
	for _, texts := range [][]string{{other, good}, {good, other}, {good, other, good}} {
		filter, err := events.ParseFilter(topicFilter(concreteSet, texts...), offer)
		if !errors.Is(err, events.ErrTopicNotSupported) || filter != nil {
			t.Errorf("%q: ParseFilter() = %v, %v, want %v", texts, filter, err, events.ErrTopicNotSupported)
		} else if !strings.Contains(err.Error(), other) {
			t.Errorf("%q: error %v, want one that quotes %s", texts, err, other)
		}
	}
}

func TestFilter_Nil(t *testing.T) {
	var filter *events.Filter
	if !filter.Match(&events.Event{Topic: "tns1:VideoSource/MotionAlarm"}) {
		t.Error("a nil Filter refused an event")
	}
}

// The prefix is looked up where the expression was written: its letters say nothing.
func TestFilter_PrefixesOfTheScope(t *testing.T) {
	topic := topicFilter(concrete, "tns1:VideoSource/MotionAlarm")
	topic.Topics[0].Prefixes = map[string]string{"tns1": "urn:acme"}
	if _, err := events.ParseFilter(topic, offer); !errors.Is(err, events.ErrTopicNotSupported) {
		t.Errorf("tns1 of another namespace: error %v, want %v", err, events.ErrTopicNotSupported)
	}
	content := contentFilter(`boolean(//tt:SimpleItem[@Name="Rule"])`)
	content.Contents[0].Prefixes = map[string]string{"tt": topicSpace}
	if _, err := events.ParseFilter(content, offer); !errors.Is(err, events.ErrContentExpression) {
		t.Errorf("tt of another namespace: error %v, want %v", err, events.ErrContentExpression)
	}
}

// crossing is what the examples of ONVIF Core section 9.4.4 are about.
func crossing(source, analytics string) *events.Event {
	return &events.Event{
		Topic: "tns1:RuleEngine/LineDetector/Crossed",
		Source: []events.Item{
			{Name: "VideoSourceConfigurationToken", Value: source},
			{Name: "VideoAnalyticsConfigurationToken", Value: analytics},
			{Name: "Rule", Value: "myImportantField"},
		},
		Data: []events.Item{{Name: "ObjectId", Value: "15"}, {Name: "IsInside", Value: "true"}},
	}
}

func TestFilter_Contents(t *testing.T) {
	const (
		yes = `boolean(//tt:SimpleItem[@Name="Rule"])`
		no  = `boolean(//tt:SimpleItem[@Name="Nothing"])`
	)
	alarm := &events.Event{
		Topic:  "tns1:VideoSource/MotionAlarm",
		Source: []events.Item{{Name: "Source", Value: "video"}},
		Data:   []events.Item{{Name: "State", Value: "true"}},
	}
	for _, tc := range []struct {
		name  string
		texts []string
		event *events.Event
		want  bool
	}{
		// The examples of ONVIF Core section 9.4.4, with the quotes of section 9.10.3 in
		// place of those that its typesetting made.
		{"source 1", []string{"boolean(//tt:SimpleItem[@Name=\"VideoSourceConfigurationToken\" and\n   @Value=\"1\"] )"},
			crossing("1", "2"), true},
		{"source 1, of 3", []string{"boolean(//tt:SimpleItem[@Name=\"VideoSourceConfigurationToken\" and\n   @Value=\"1\"] )"},
			crossing("3", "1"), false},
		{"no analytics", []string{"not( boolean(//tt:SimpleItem[@Name=\"VideoAnalyticsConfigurationToken\"\n    ] ) )"},
			alarm, true},
		{"no analytics, of some", []string{"not( boolean(//tt:SimpleItem[@Name=\"VideoAnalyticsConfigurationToken\"\n    ] ) )"},
			crossing("1", "2"), false},
		{"analytics 2 on source 1", []string{`
			boolean(//tt:SimpleItem[@Name="VideoAnalyticsConfigurationToken" and
			                        @Value="2"] )
			and
			boolean(//tt:SimpleItem[@Name="VideoSourceConfigurationToken" and
			                        @Value="1"] )`}, crossing("1", "2"), true},
		{"analytics 2 on source 1, of 1 on 2", []string{`
			boolean(//tt:SimpleItem[@Name="VideoAnalyticsConfigurationToken" and
			                        @Value="2"] )
			and
			boolean(//tt:SimpleItem[@Name="VideoSourceConfigurationToken" and
			                        @Value="1"] )`}, crossing("2", "1"), false},
		{"source 1 without analytics", []string{`
			boolean(//tt:SimpleItem[@Name="VideoSourceConfigurationToken" and @Value="1"] )
			and
			not(boolean(//tt:SimpleItem[@Name="VideoAnalyticsConfigurationToken"
			] ))`}, crossing("1", "2"), false},
		{"inside the field", []string{`
			boolean(//tt:SimpleItem[@Name="IsInside" and @Value="true"] )
			and
			boolean(//tt:SimpleItem[@Name="Rule" and @Value="myImportantField"] )`}, crossing("1", "2"), true},

		// And binds tighter than or, on either side of it, and in the brackets too.
		{"or, and", []string{yes + " or " + no + " and " + no}, crossing("1", "2"), true},
		{"and, or", []string{no + " and " + no + " or " + yes}, crossing("1", "2"), true},
		{"or in parentheses, and", []string{"(" + yes + " or " + no + ") and " + no}, crossing("1", "2"), false},
		{"or, and, in the brackets", []string{`boolean(//SimpleItem[@Name="Rule" or @Name="No" and @Name="No"])`},
			crossing("1", "2"), true},
		{"and, or, in the brackets", []string{`boolean(//SimpleItem[@Name="No" and @Name="No" or @Name="Rule"])`},
			crossing("1", "2"), true},
		{"or in parentheses, and, in the brackets",
			[]string{`boolean(//SimpleItem[(@Name="Rule" or @Name="No") and @Value="No"])`}, crossing("1", "2"), false},
		{"or, at length", []string{no + " or " + no + " or " + yes}, crossing("1", "2"), true},
		{"and, at length", []string{yes + " and " + yes + " and " + no}, crossing("1", "2"), false},
		{"not binds to its parentheses", []string{"not(" + yes + ") or " + yes}, crossing("1", "2"), true},
		{"not of an or", []string{"not(" + no + " or " + yes + ")"}, crossing("1", "2"), false},
		{"not not", []string{"not(not(" + yes + "))"}, crossing("1", "2"), true},

		// The two tests of a pair of brackets are about one item.
		{"a name and the value of another", []string{`boolean(//tt:SimpleItem[@Name="Rule" and @Value="15"])`},
			crossing("1", "2"), false},
		{"an item that is not", []string{`boolean(//tt:SimpleItem[not(@Name="Source" or @Name="State")])`}, alarm, false},
		{"an item that is not, among others", []string{`boolean(//tt:SimpleItem[not(@Name="Source")])`}, alarm, true},
		{"a value alone", []string{`boolean(//tt:SimpleItem[@Value="15"])`}, crossing("1", "2"), true},
		{"an empty value", []string{`boolean(//tt:SimpleItem[@Name="VideoAnalyticsConfigurationToken" and @Value=""])`},
			crossing("1", ""), true},

		{"no prefix", []string{`boolean(//SimpleItem[@Name="Rule"])`}, crossing("1", "2"), true},
		{"another prefix", []string{`boolean(//s:SimpleItem[@Name="Rule"])`}, crossing("1", "2"), true},
		{"single quotes", []string{`boolean(//SimpleItem[@Name='Rule'])`}, crossing("1", "2"), true},
		{"a quote in the other quotes", []string{`boolean(//SimpleItem[@Name="Ru'le" or @Name='Ru"le' or @Name="Rule"])`},
			crossing("1", "2"), true},
		{"other letters", []string{`boolean(//SimpleItem[@Name="rule"])`}, crossing("1", "2"), false},
		{"a blank in a string", []string{`boolean(//SimpleItem[@Name="Rule "])`}, crossing("1", "2"), false},
		{"blanks wherever they may be",
			[]string{"\n boolean\t( // tt:SimpleItem [ @ Name = \"Rule\" and not ( @ Value\r= 'x' ) ] ) "}, crossing("1", "2"), true},
		{"no blank", []string{`not(boolean(//SimpleItem[@Name="No"or@Value="No"]))and boolean(//SimpleItem[@Name="Rule"])`},
			crossing("1", "2"), true},
		{"an element", []string{`boolean(//tt:ElementItem[@Name="Rule"])`}, crossing("1", "2"), false},
		{"no element", []string{`not(boolean(//ElementItem[@Name="Rule"]))`}, crossing("1", "2"), true},

		{"two expressions, both true", []string{yes, yes}, crossing("1", "2"), true},
		{"two expressions, one true", []string{yes, no}, crossing("1", "2"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseFilter(t, contentFilter(tc.texts...), offer).Match(tc.event); got != tc.want {
				t.Errorf("Match() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFilter_TopicsAndContents(t *testing.T) {
	spec := topicFilter(concreteSet, "tns1:RuleEngine//.")
	spec.Contents = contentFilter(`boolean(//SimpleItem[@Value="1"])`).Contents
	filter := parseFilter(t, spec, offer)
	moved := crossing("1", "2")
	moved.Topic = "tns1:VideoSource/MotionAlarm"
	for _, tc := range []struct {
		name  string
		event *events.Event
		want  bool
	}{
		{"both", crossing("1", "2"), true},
		{"the topic alone", crossing("3", "4"), false},
		{"the content alone", moved, false},
	} {
		if got := filter.Match(tc.event); got != tc.want {
			t.Errorf("%s: Match() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// nested is a filter within that many parentheses and brackets, its own three counted.
func nested(depth int) string {
	const own = 3
	return strings.Repeat("not(", depth-own) + `boolean(//SimpleItem[(@Name="Rule")])` + strings.Repeat(")", depth-own)
}

func TestParseFilter_Refused(t *testing.T) {
	const good = `boolean(//tt:SimpleItem[@Name="Rule"])`
	long := strings.Repeat("a", 5000)
	many := map[string]string{}
	for i := range 33 {
		many[fmt.Sprint("p", i)] = topicSpace
	}
	withPrefixes := func(spec camera.FilterSpec, scope map[string]string) camera.FilterSpec {
		for _, all := range [][]camera.Expression{spec.Topics, spec.Contents} {
			for i := range all {
				all[i].Prefixes = scope
			}
		}
		return spec
	}
	withDialect := func(spec camera.FilterSpec, dialect string) camera.FilterSpec {
		for _, all := range [][]camera.Expression{spec.Topics, spec.Contents} {
			for i := range all {
				all[i].Dialect = dialect
			}
		}
		return spec
	}
	both := topicFilter(concrete, slices.Repeat([]string{"tns1:VideoSource/MotionAlarm"}, 16)...)
	both.Contents = contentFilter(good).Contents

	for _, tc := range []struct {
		name string
		spec camera.FilterSpec
		want error
	}{
		{"no dialect for a topic", topicFilter("", "tns1:VideoSource/MotionAlarm"), events.ErrDialect},
		{"another for a topic", topicFilter("http://docs.oasis-open.org/wsn/t-1/TopicExpression/Full", "tns1:VideoSource//."),
			events.ErrDialect},
		{"that of a content for a topic", topicFilter(itemFilter, "tns1:VideoSource/MotionAlarm"), events.ErrDialect},
		{"no dialect for a content", withDialect(contentFilter(good), ""), events.ErrDialect},
		{"XPath for a content", withDialect(contentFilter(good), "http://www.w3.org/TR/1999/REC-xpath-19991116"), events.ErrDialect},
		{"that of a topic for a content", withDialect(contentFilter(good), concreteSet), events.ErrDialect},
		{"a dialect too long", topicFilter(long, "tns1:VideoSource/MotionAlarm"), events.ErrDialect},

		{"an empty topic", topicFilter(concreteSet, ""), events.ErrTopicExpression},
		{"a blank topic", topicFilter(concrete, " \n"), events.ErrTopicExpression},
		{"a bar with nothing after", topicFilter(concreteSet, "tns1:VideoSource//.|"), events.ErrTopicExpression},
		{"a bar in Concrete", topicFilter(concrete, "tns1:VideoSource/MotionAlarm|tns1:VideoAnalytics"), events.ErrTopicExpression},
		{"a sub-tree in Concrete", topicFilter(concrete, "tns1:VideoSource//."), events.ErrTopicExpression},
		{"no prefix", topicFilter(concrete, "VideoSource/MotionAlarm"), events.ErrTopicExpression},
		{"an empty prefix", topicFilter(concrete, ":VideoSource/MotionAlarm"), events.ErrTopicExpression},
		{"a prefix not declared", topicFilter(concrete, "x:VideoSource/MotionAlarm"), events.ErrTopicExpression},
		{"a prefix not declared, in the second name", topicFilter(concrete, "tns1:VideoSource/x:MotionAlarm"), events.ErrTopicExpression},
		{"no scope", withPrefixes(topicFilter(concrete, "tns1:VideoSource/MotionAlarm"), nil), events.ErrTopicExpression},
		{"two prefixes", topicFilter(concrete, "tns1:tns1:VideoSource"), events.ErrTopicExpression},
		{"a slash first", topicFilter(concrete, "/tns1:VideoSource/MotionAlarm"), events.ErrTopicExpression},
		{"a slash last", topicFilter(concreteSet, "tns1:VideoSource/"), events.ErrTopicExpression},
		{"any depth in the middle", topicFilter(concreteSet, "tns1:RuleEngine//Crossed"), events.ErrTopicExpression},
		{"a star", topicFilter(concreteSet, "tns1:RuleEngine/*/Crossed"), events.ErrTopicExpression},
		{"a sub-tree twice", topicFilter(concreteSet, "tns1:RuleEngine//.//."), events.ErrTopicExpression},
		{"a blank in a path", topicFilter(concrete, "tns1:VideoSource /MotionAlarm"), events.ErrTopicExpression},
		{"a digit first", topicFilter(concrete, "tns1:1VideoSource/MotionAlarm"), events.ErrTopicExpression},
		{"a good path, then a bad one", topicFilter(concreteSet, "tns1:VideoSource//.|tns1:"), events.ErrTopicExpression},
		{"a topic too long", topicFilter(concrete, "tns1:"+long), events.ErrTopicExpression},
		{"too many topics", topicFilter(concrete, slices.Repeat([]string{"tns1:VideoSource/MotionAlarm"}, 17)...),
			events.ErrTopicExpression},
		{"too many prefixes", withPrefixes(topicFilter(concrete, "p1:VideoSource/MotionAlarm"), many), events.ErrTopicExpression},
		{"a namespace too long", withPrefixes(topicFilter(concrete, "tns1:VideoSource/MotionAlarm"),
			map[string]string{"tns1": topicSpace, "x": long}), events.ErrTopicExpression},

		{"a topic not offered", topicFilter(concrete, "tns1:PTZController/PTZPreset/Reached"), events.ErrTopicNotSupported},
		{"a node which is no topic", topicFilter(concrete, "tns1:RuleEngine"), events.ErrTopicNotSupported},
		{"the start of a name", topicFilter(concreteSet, "tns1:RuleEng//."), events.ErrTopicNotSupported},
		{"under a topic", topicFilter(concreteSet, "tns1:VideoSource/MotionAlarm/Deeper//."), events.ErrTopicNotSupported},
		{"other letters", topicFilter(concrete, "tns1:videosource/MotionAlarm"), events.ErrTopicNotSupported},
		{"another namespace", topicFilter(concrete, "acme:VideoSource/MotionAlarm"), events.ErrTopicNotSupported},
		{"the namespace of the schema", topicFilter(concrete, "tt:VideoSource/MotionAlarm"), events.ErrTopicNotSupported},
		{"another namespace, in the second name", topicFilter(concrete, "tns1:VideoSource/acme:MotionAlarm"), events.ErrTopicNotSupported},
		{"nothing of two", topicFilter(concreteSet, "tns1:PTZController//.|tns1:Monitoring//."), events.ErrTopicNotSupported},

		{"an empty content", contentFilter(""), events.ErrContentExpression},
		{"half of an or", contentFilter(good + " or "), events.ErrContentExpression},
		{"half of an and", contentFilter("and " + good), events.ErrContentExpression},
		{"two with nothing between", contentFilter(good + good), events.ErrContentExpression},
		{"a parenthesis open", contentFilter("(" + good), events.ErrContentExpression},
		{"a parenthesis too many", contentFilter(good + ")"), events.ErrContentExpression},
		{"a bracket for a parenthesis", contentFilter("[" + good + "]"), events.ErrContentExpression},
		{"empty parentheses", contentFilter("()"), events.ErrContentExpression},
		{"not without parentheses", contentFilter("not " + good), events.ErrContentExpression},
		{"no boolean", contentFilter(`//tt:SimpleItem[@Name="Rule"]`), events.ErrContentExpression},
		{"no test", contentFilter(`boolean(//tt:SimpleItem)`), events.ErrContentExpression},
		{"an empty test", contentFilter(`boolean(//tt:SimpleItem[])`), events.ErrContentExpression},
		{"two tests", contentFilter(`boolean(//tt:SimpleItem[@Name="Rule"][@Value="1"])`), events.ErrContentExpression},
		{"one slash", contentFilter(`boolean(/tt:SimpleItem[@Name="Rule"])`), events.ErrContentExpression},
		{"another element", contentFilter(`boolean(//tt:Source[@Name="Rule"])`), events.ErrContentExpression},
		{"other letters for the element", contentFilter(`boolean(//tt:simpleItem[@Name="Rule"])`), events.ErrContentExpression},
		{"another attribute", contentFilter(`boolean(//tt:SimpleItem[@Type="Rule"])`), events.ErrContentExpression},
		{"an attribute alone", contentFilter(`boolean(//tt:SimpleItem[@Name])`), events.ErrContentExpression},
		{"an attribute without its sign", contentFilter(`boolean(//tt:SimpleItem[Name="Rule"])`), events.ErrContentExpression},
		{"another comparison", contentFilter(`boolean(//tt:SimpleItem[@Name!="Rule"])`), events.ErrContentExpression},
		{"no quotes", contentFilter(`boolean(//tt:SimpleItem[@Name=Rule])`), events.ErrContentExpression},
		{"a quote open", contentFilter(`boolean(//tt:SimpleItem[@Name="Rule])`), events.ErrContentExpression},
		{"two kinds of quote", contentFilter(`boolean(//tt:SimpleItem[@Name="Rule'])`), events.ErrContentExpression},
		{"curly quotes", contentFilter(`boolean(//tt:SimpleItem[@Name=”Rule”])`), events.ErrContentExpression},
		{"a prefix not declared for the element", contentFilter(`boolean(//x:SimpleItem[@Name="Rule"])`), events.ErrContentExpression},
		{"another namespace for the element", contentFilter(`boolean(//acme:SimpleItem[@Name="Rule"])`), events.ErrContentExpression},
		{"a blank in a prefixed name", contentFilter(`boolean(//tt: SimpleItem[@Name="Rule"])`), events.ErrContentExpression},
		{"words run together", contentFilter("not(" + good + ") andnot(" + good + ")"), events.ErrContentExpression},
		{"capital letters", contentFilter(good + " AND " + good), events.ErrContentExpression},
		{"nested too deep", contentFilter(nested(33)), events.ErrContentExpression},
		{"a bracket too deep", contentFilter(strings.Repeat("not(", 31) + good + strings.Repeat(")", 31)), events.ErrContentExpression},
		{"nested out of measure", contentFilter(strings.Repeat("(", 4096)), events.ErrContentExpression},
		{"a content too long", contentFilter(good + strings.Repeat(" ", 4096)), events.ErrContentExpression},
		{"too many contents, with the topics", both, events.ErrContentExpression},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter, err := events.ParseFilter(tc.spec, offer)
			if !errors.Is(err, tc.want) || filter != nil {
				t.Fatalf("ParseFilter() = %v, %v, want %v", filter, err, tc.want)
			}
			if n := len(err.Error()); n > 400 {
				t.Errorf("an error of %d bytes: %v", n, err)
			}
		})
	}
}

func TestParseFilter_Limits(t *testing.T) {
	if !parseFilter(t, contentFilter(nested(31)), offer).Match(crossing("1", "2")) { // not 28 times
		t.Error("a filter nested 31 deep refused the event")
	}
	if parseFilter(t, contentFilter(nested(32)), offer).Match(crossing("1", "2")) {
		t.Error("a filter nested 32 deep, one negation more, let the event through")
	}
	const item = `boolean(//SimpleItem[@Name="Rule"])`
	if !parseFilter(t, contentFilter(strings.Repeat("(", 30)+item+strings.Repeat(")", 30)), offer).Match(crossing("1", "2")) {
		t.Error("a filter whose brackets are the 32nd refused the event")
	}
	// It is the depth that this limit bounds, and not the number of parentheses.
	const good = `(boolean(//SimpleItem[@Name="Rule"]))`
	if !parseFilter(t, contentFilter(good+strings.Repeat(" and "+good, 41)), offer).Match(crossing("1", "2")) {
		t.Error("a filter of 42 terms refused the event")
	}
}

// names is that many tests of a name, each true of a crossing.
func names(n int) string { return strings.Repeat(`@Name="Rule"or`, n-1) + `@Name="Rule"` }

// What a filter costs is bounded over all its content expressions together: each of
// these is let through at the limit, and refused one beyond.
func TestParseFilter_LimitsOfAllContents(t *testing.T) {
	const (
		text, operands = 4096, 128
		head, tail     = `boolean(//SimpleItem[`, `])`
		one            = head + `@Name="Rule"` + tail // of two operands
	)
	padded := func(size int) string { return one + strings.Repeat(" ", size-len(one)) }
	for _, tc := range []struct {
		name       string
		at, beyond []string
	}{
		{"text", []string{padded(text)}, []string{padded(text + 1)}},
		{"text of two", []string{padded(text / 2), padded(text / 2)}, []string{padded(text / 2), padded(text/2 + 1)}},
		{"text of sixteen", slices.Repeat([]string{padded(text / 16)}, 16),
			append(slices.Repeat([]string{padded(text / 16)}, 15), padded(text/16+1))},

		{"tests of items", []string{one + strings.Repeat("and "+one, operands/2-1)},
			[]string{"(" + one + ")" + strings.Repeat("and "+one, operands/2-1)}},
		{"tests of attributes", []string{head + names(operands-1) + tail}, []string{head + names(operands) + tail}},
		{"nots", []string{"not(not(" + head + "not(not(" + names(operands-5) + "))" + tail + "))"},
			[]string{"not(not(" + head + "not(not(" + names(operands-4) + "))" + tail + "))"}},
		{"parentheses", []string{"((" + head + "((" + names(operands-5) + "))" + tail + "))"},
			[]string{"((" + head + "((" + names(operands-4) + "))" + tail + "))"}},
		{"operands of sixteen", slices.Repeat([]string{head + names(operands/16-1) + tail}, 16),
			append(slices.Repeat([]string{head + names(operands/16-1) + tail}, 15), head+names(operands/16)+tail)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !parseFilter(t, contentFilter(tc.at...), offer).Match(crossing("1", "2")) {
				t.Error("at the limit, it refused the event")
			}
			filter, err := events.ParseFilter(contentFilter(tc.beyond...), offer)
			if !errors.Is(err, events.ErrContentExpression) || !errors.Is(err, camera.ErrBadSetting) || filter != nil {
				t.Fatalf("one beyond: ParseFilter() = %v, %v, want %v and %v", filter, err,
					events.ErrContentExpression, camera.ErrBadSetting)
			}
			if !strings.Contains(err.Error(), "want at most") && !strings.Contains(err.Error(), "of over 4096 bytes") {
				t.Errorf("error %v, want one that says what is wanted", err)
			}
		})
	}
}

// What an error quotes is on one line, and of 64 characters at most.
func TestParseFilter_Quotes(t *testing.T) {
	name := strings.Repeat("ж", 65)
	for _, spec := range []camera.FilterSpec{
		topicFilter(name, "tns1:VideoSource/MotionAlarm"),
		topicFilter(concrete, name+":VideoSource/MotionAlarm"),
		topicFilter(concrete, "tns1:"+name+"/*"),
		topicFilter(concrete, "tns1:"+name+"/MotionAlarm"),
		contentFilter(name),
		contentFilter(`boolean(//` + name + `:SimpleItem[@Name="Rule"])`),
		contentFilter(`boolean(//SimpleItem[@Name="Rule" "` + name + `"])`),
	} {
		_, err := events.ParseFilter(spec, offer)
		if err == nil {
			t.Errorf("%v was accepted", spec)
		} else if strings.Contains(err.Error(), name) || strings.Count(err.Error(), "ж") > 64 {
			t.Errorf("the error quotes too much: %v", err)
		}
	}
	if _, err := events.ParseFilter(topicFilter(concrete, "tns1:Video\nSource"), offer); err == nil ||
		strings.Contains(err.Error(), "\n") {
		t.Errorf("error %q, want one on one line", err)
	}
}

// FuzzFilter gives any text to the readers of the three dialects.
func FuzzFilter(f *testing.F) {
	for _, topic := range []string{
		"tns1:RuleEngine/FieldDetector//.", "tns1:VideoAnalytics//.|tns1:RuleEngine//.", "tns1:VideoSource/MotionAlarm",
		" tns1:a | acme:b/c ", "tns1:", "//.", "|", ":", "tns1:é·/ü\u0301//.", "tns1:\xff",
	} {
		f.Add(topic)
	}
	for _, content := range []string{
		`boolean(//tt:SimpleItem[@Name="VideoSourceConfigurationToken" and @Value="1"] )`,
		`not(boolean(//SimpleItem[(@Name='a' or @Name="b") and not(@Value="")])) or boolean(//ElementItem[@Name="c"])`,
		nested(32), nested(33), `boolean(//SimpleItem[` + names(127) + `])`, `boolean(//SimpleItem[` + names(128) + `])`,
		strings.Repeat("(", 100), strings.Repeat("not(", 40), `"`, `boolean(//tt:SimpleItem[@Name="`, "\xff", "not",
	} {
		f.Add(content)
	}
	f.Fuzz(func(t *testing.T, text string) {
		for _, spec := range []camera.FilterSpec{
			topicFilter(concrete, text), topicFilter(concreteSet, text), contentFilter(text),
		} {
			filter, err := events.ParseFilter(spec, offer)
			if err == nil {
				for _, topic := range offer {
					filter.Match(&events.Event{Topic: topic.Path})
				}
				filter.Match(crossing("1", "2"))
				continue
			}
			known := errors.Is(err, events.ErrTopicExpression) || errors.Is(err, events.ErrTopicNotSupported) ||
				errors.Is(err, events.ErrContentExpression)
			if !known || filter != nil {
				t.Fatalf("ParseFilter(%q) = %v, %v", text, filter, err)
			}
			// 64 characters, each written in ten at most, as \U0010ffff.
			if n := len(err.Error()); n > 1000 {
				t.Fatalf("ParseFilter(%q): an error of %d bytes", text, n)
			}
		}
		// What the narrower dialect takes, the wider one takes for the same.
		narrow, err := events.ParseFilter(topicFilter(concrete, text), offer)
		if err != nil {
			return
		}
		wide, err := events.ParseFilter(topicFilter(concreteSet, text), offer)
		if err != nil {
			t.Fatalf("%q is of Concrete, and not of ConcreteSet: %v", text, err)
		}
		for _, topic := range offer {
			e := &events.Event{Topic: topic.Path}
			if narrow.Match(e) != wide.Match(e) {
				t.Fatalf("%q does not mean the same in both dialects for %s", text, topic.Path)
			}
		}
	})
}
