package opengfw

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
)

const MAX_RULE_BYTES = 512 << 10
const MAX_RULE_COUNT = 2048

func validate_rules(raw string) (int, error) {
	if len(raw) > MAX_RULE_BYTES {
		return 0, fmt.Errorf("防火墙规则超出大小限制")
	}
	if empty_rules(raw) {
		return 0, nil
	}
	decoder := yaml.NewDecoder(strings.NewReader(raw))
	var root yaml.Node
	if err := decoder.Decode(&root); err != nil || len(root.Content) != 1 {
		return 0, fmt.Errorf("防火墙规则不是有效的 YAML")
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return 0, fmt.Errorf("防火墙规则只能包含一个 YAML 文档")
	}
	rules := root.Content[0]
	if rules.Kind != yaml.SequenceNode || rules.Tag != "!!seq" || rules.Anchor != "" || len(rules.Content) > MAX_RULE_COUNT {
		return 0, fmt.Errorf("防火墙规则必须是最多 %d 项的列表", MAX_RULE_COUNT)
	}
	for i, rule := range rules.Content {
		if !valid_rule(rule) {
			return 0, fmt.Errorf("第 %d 条防火墙规则结构无效", i+1)
		}
	}
	return len(rules.Content), nil
}

func empty_rules(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return false
		}
	}
	return true
}

func valid_rule(rule *yaml.Node) bool {
	fields, ok := rule_fields(rule)
	if !ok || !rule_text(fields["name"]) || !rule_expression(fields["expr"]) {
		return false
	}
	var action string
	logged := false
	for key, value := range fields {
		switch key {
		case "name", "expr":
		case "action":
			if !rule_text(value) {
				return false
			}
			action = value.Value
			switch action {
			case "allow", "block", "drop", "modify":
			default:
				return false
			}
		case "log":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!bool" {
				return false
			}
			if err := value.Decode(&logged); err != nil {
				return false
			}
		case "modifier":
			if !valid_modifier(value) {
				return false
			}
		default:
			return false
		}
	}
	return (action != "" || logged) && (action == "modify") == (fields["modifier"] != nil)
}

func valid_modifier(node *yaml.Node) bool {
	fields, ok := rule_fields(node)
	if !ok || !rule_text(fields["name"]) {
		return false
	}
	if len(fields) == 1 {
		return true
	}
	args := fields["args"]
	return len(fields) == 2 && args != nil && args.Kind == yaml.MappingNode && valid_rule_value(args, 0)
}

func rule_fields(node *yaml.Node) (map[string]*yaml.Node, bool) {
	if node.Kind != yaml.MappingNode || node.Tag != "!!map" || node.Anchor != "" {
		return nil, false
	}
	fields := make(map[string]*yaml.Node, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if !rule_text(key) || fields[key.Value] != nil || value.Anchor != "" || value.Kind == yaml.AliasNode {
			return nil, false
		}
		fields[key.Value] = value
	}
	return fields, true
}

func rule_text(node *yaml.Node) bool {
	return node != nil && node.Kind == yaml.ScalarNode && node.Tag == "!!str" && node.Anchor == "" && strings.TrimSpace(node.Value) != ""
}

func rule_expression(node *yaml.Node) bool {
	return rule_text(node) || (node != nil && node.Kind == yaml.ScalarNode && node.Tag == "!!bool" && node.Anchor == "")
}

func valid_rule_value(node *yaml.Node, depth int) bool {
	if depth > 16 || node.Anchor != "" {
		return false
	}
	switch node.Kind {
	case yaml.MappingNode:
		fields, ok := rule_fields(node)
		if !ok {
			return false
		}
		for _, value := range fields {
			if !valid_rule_value(value, depth+1) {
				return false
			}
		}
	case yaml.SequenceNode:
		if node.Tag != "!!seq" {
			return false
		}
		for _, value := range node.Content {
			if !valid_rule_value(value, depth+1) {
				return false
			}
		}
	case yaml.ScalarNode:
		switch node.Tag {
		case "!!str", "!!bool", "!!int", "!!float", "!!null":
		default:
			return false
		}
	default:
		return false
	}
	return true
}
