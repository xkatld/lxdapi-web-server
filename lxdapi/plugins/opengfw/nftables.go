package opengfw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"lxdapi/pkg/fileperm"
	"lxdapi/pkg/logger"
)

const (
	NFT_FAMILY       = "inet"
	NFT_TABLE        = "opengfw"
	NFT_ENGINE_TABLE = "opengfw_internal"
	NFT_CHAIN        = "forward"
	NFT_BRIDGE       = "lxdbr0"
	NFT_INPUT        = "iifname"
	NFT_OUTPUT       = "oifname"
	NFT_ACCEPT       = "accept"
	NFT_DROP         = "drop"
	NFT_QUEUE        = "queue"
	NFT_QUEUE_NUM    = 100
	NFT_MARK_ACCEPT  = 1001
	NFT_MARK_DROP    = 1002
)

var forward_rule_order = [...]NftRuleKind{
	{NFT_INPUT, NFT_ACCEPT},
	{NFT_INPUT, NFT_DROP},
	{NFT_OUTPUT, NFT_ACCEPT},
	{NFT_OUTPUT, NFT_DROP},
	{NFT_INPUT, NFT_QUEUE},
	{NFT_OUTPUT, NFT_QUEUE},
}

type NFTablesManager struct {
	queue_num int
}

type NftTable struct {
	Family string `json:"family"`
	Name   string `json:"name"`
}

type NftRule struct {
	Family  string            `json:"family"`
	Table   string            `json:"table"`
	Chain   string            `json:"chain"`
	Handle  uint64            `json:"handle,omitempty"`
	Expr    []json.RawMessage `json:"expr,omitempty"`
	Comment string            `json:"comment,omitempty"`
}

type NftRuleKind struct {
	direction string
	action    string
}

type NftExpression struct {
	Match *struct {
		Op    string          `json:"op"`
		Left  json.RawMessage `json:"left"`
		Right json.RawMessage `json:"right"`
	} `json:"match"`
	Queue *struct {
		Num   json.RawMessage `json:"num"`
		Flags json.RawMessage `json:"flags"`
	} `json:"queue"`
	Accept json.RawMessage `json:"accept"`
	Drop   json.RawMessage `json:"drop"`
}

type NftOutput struct {
	Entries []struct {
		Table *NftTable `json:"table"`
		Chain *struct {
			Family string `json:"family"`
			Table  string `json:"table"`
			Name   string `json:"name"`
		} `json:"chain"`
		Rule *NftRule `json:"rule"`
	} `json:"nftables"`
}

type NftManagedRule struct {
	rule        NftRule
	kind        NftRuleKind
	next_handle uint64
	canonical   bool
}

type NftForwardRules struct {
	table_exists bool
	chain_exists bool
	managed      []NftManagedRule
}

type NftCommand map[string]map[string]any

func NewNFTablesManager(queue_num int) *NFTablesManager {
	return &NFTablesManager{queue_num: queue_num}
}

func (m *NFTablesManager) Setup() error {
	rules, err := m.forward_rules()
	if err != nil {
		return err
	}
	if rules.in_order() {
		return persist_ruleset()
	}
	var commands []NftCommand
	if !rules.table_exists {
		commands = append(commands, NftCommand{"add": {"table": NftTable{Family: NFT_FAMILY, Name: NFT_TABLE}}})
	}
	if !rules.chain_exists {
		commands = append(commands, NftCommand{"add": {"chain": map[string]any{
			"family": NFT_FAMILY, "table": NFT_TABLE, "name": NFT_CHAIN, "type": "filter", "hook": "forward", "prio": 0,
		}}})
	}
	var position uint64
	if len(rules.managed) != 0 {
		position = rules.managed[0].rule.Handle
	}
	for _, kind := range forward_rule_order {
		commands = append(commands, place_rule(m.forward_rule(kind), position))
	}
	commands = append(commands, rules.delete_commands()...)
	if err := apply_nft_commands(commands); err != nil {
		return fmt.Errorf("设置防火墙转发规则失败: %w", err)
	}
	if err := persist_ruleset(); err != nil {
		if rollback_err := m.rollback_setup(rules); rollback_err != nil {
			return errors.Join(err, fmt.Errorf("回滚防火墙转发规则失败: %w", rollback_err))
		}
		return err
	}
	return nil
}

func (m *NFTablesManager) rollback_setup(previous NftForwardRules) error {
	if !previous.table_exists {
		return apply_nft_commands([]NftCommand{{"delete": {"table": NftTable{Family: NFT_FAMILY, Name: NFT_TABLE}}}})
	}
	if !previous.chain_exists {
		return apply_nft_commands([]NftCommand{{"delete": {"chain": map[string]string{
			"family": NFT_FAMILY, "table": NFT_TABLE, "name": NFT_CHAIN,
		}}}})
	}
	current, err := m.forward_rules()
	if err != nil {
		return err
	}
	commands := current.delete_commands()
	for _, rule := range previous.managed {
		commands = append(commands, place_rule(rule.rule, rule.next_handle))
	}
	return apply_nft_commands(commands)
}


func (m *NFTablesManager) Remove() error {
	rules, err := m.forward_rules()
	if err == nil {
		err = apply_nft_commands(rules.delete_commands())
		if err != nil {
			err = fmt.Errorf("移除防火墙转发规则失败: %w", err)
		}
	}
	if err := errors.Join(err, m.RemoveEngineTable()); err != nil {
		return err
	}
	return persist_ruleset()
}

func (m *NFTablesManager) RemoveEngineTable() error {
	exists, err := engine_table_exists(context.Background())
	if err != nil || !exists {
		return err
	}
	err = exec.Command("nft", "delete", "table", NFT_FAMILY, NFT_ENGINE_TABLE).Run()
	if err == nil {
		return nil
	}
	exists, query_err := engine_table_exists(context.Background())
	if query_err == nil && !exists {
		return nil
	}
	return errors.Join(fmt.Errorf("清理防火墙引擎占位表失败: %w", err), query_err)
}

func engine_table_exists(ctx context.Context) (bool, error) {
	output, err := exec.CommandContext(ctx, "nft", "-j", "list", "tables").Output()
	if err != nil {
		return false, fmt.Errorf("查询防火墙引擎占位表失败: %w", err)
	}
	return parse_engine_table(output)
}

func parse_engine_table(output []byte) (bool, error) {
	parsed, err := parse_nft_output(output)
	if err != nil {
		return false, err
	}
	engine_table := NftTable{Family: NFT_FAMILY, Name: NFT_ENGINE_TABLE}
	for _, entry := range parsed.Entries {
		if entry.Table != nil && *entry.Table == engine_table {
			return true, nil
		}
	}
	return false, nil
}

func persist_ruleset() error {
	ruleset, err := exec.Command("nft", "list", "ruleset").Output()
	if err != nil {
		return fmt.Errorf("导出防火墙规则失败: %w", err)
	}
	if err := fileperm.WritePrivateFile("/etc/nftables.conf", ruleset); err != nil {
		return fmt.Errorf("持久化防火墙规则失败: %w", err)
	}
	return nil
}

func (m *NFTablesManager) forward_rules() (NftForwardRules, error) {
	output, err := exec.Command("nft", "-j", "-a", "list", "ruleset").Output()
	if err != nil {
		return NftForwardRules{}, fmt.Errorf("查询防火墙规则失败: %w", err)
	}
	return parse_forward_rules(output, m.queue_num)
}

func parse_forward_rules(output []byte, queue_num int) (NftForwardRules, error) {
	parsed, err := parse_nft_output(output)
	if err != nil {
		return NftForwardRules{}, err
	}
	var rules NftForwardRules
	var next_handle uint64
	forward_table := NftTable{Family: NFT_FAMILY, Name: NFT_TABLE}
	for _, entry := range slices.Backward(parsed.Entries) {
		if entry.Table != nil && *entry.Table == forward_table {
			rules.table_exists = true
		}
		if chain := entry.Chain; chain != nil && chain.Family == NFT_FAMILY && chain.Table == NFT_TABLE && chain.Name == NFT_CHAIN {
			rules.table_exists = true
			rules.chain_exists = true
		}
		rule := entry.Rule
		if rule == nil || rule.Family != NFT_FAMILY || rule.Table != NFT_TABLE || rule.Chain != NFT_CHAIN {
			continue
		}
		rules.table_exists = true
		rules.chain_exists = true
		kind, canonical := match_forward_rule(rule, queue_num)
		if kind.action == "" {
			next_handle = rule.Handle
			continue
		}
		if rule.Handle == 0 {
			return NftForwardRules{}, fmt.Errorf("匹配的防火墙规则缺少句柄")
		}
		rules.managed = append(rules.managed, NftManagedRule{rule: *rule, kind: kind, next_handle: next_handle, canonical: canonical})
	}
	slices.Reverse(rules.managed)
	return rules, nil
}

func parse_nft_output(output []byte) (NftOutput, error) {
	var parsed NftOutput
	if err := json.Unmarshal(output, &parsed); err != nil {
		return NftOutput{}, fmt.Errorf("解析防火墙规则失败: %w", err)
	}
	if parsed.Entries == nil {
		return NftOutput{}, fmt.Errorf("防火墙查询结果缺少规则集")
	}
	return parsed, nil
}

func match_forward_rule(rule *NftRule, queue_num int) (NftRuleKind, bool) {
	var expressions [3]NftExpression
	if len(rule.Expr) < 2 || len(rule.Expr) > len(expressions) {
		return NftRuleKind{}, false
	}
	for i, raw := range rule.Expr {
		if json.Unmarshal(raw, &expressions[i]) != nil {
			return NftRuleKind{}, false
		}
	}
	direction := match_direction(expressions[0])
	if direction != NFT_INPUT && direction != NFT_OUTPUT {
		return NftRuleKind{}, false
	}
	if len(rule.Expr) == 2 {
		queue := expressions[1].Queue
		var num *int
		if queue != nil && json.Unmarshal(queue.Num, &num) == nil && num != nil && *num == queue_num {
			flags := queue_flags(queue.Flags)
			if slices.Contains(flags, "bypass") {
				return NftRuleKind{direction, NFT_QUEUE}, len(flags) == 1
			}
		}
		return NftRuleKind{}, false
	}
	switch {
	case string(expressions[2].Accept) == "null" && match_conn_mark(expressions[1], NFT_MARK_ACCEPT):
		return NftRuleKind{direction, NFT_ACCEPT}, true
	case string(expressions[2].Drop) == "null" && match_conn_mark(expressions[1], NFT_MARK_DROP):
		return NftRuleKind{direction, NFT_DROP}, true
	default:
		return NftRuleKind{}, false
	}
}

func match_direction(expr NftExpression) string {
	match := expr.Match
	if match == nil || match.Op != "==" {
		return ""
	}
	var bridge string
	if json.Unmarshal(match.Right, &bridge) != nil || bridge != NFT_BRIDGE {
		return ""
	}
	var left struct {
		Meta struct {
			Key string `json:"key"`
		} `json:"meta"`
	}
	if json.Unmarshal(match.Left, &left) != nil {
		return ""
	}
	return left.Meta.Key
}

func match_conn_mark(expr NftExpression, mark int) bool {
	match := expr.Match
	if match == nil || match.Op != "==" {
		return false
	}
	var left struct {
		Ct struct {
			Key string `json:"key"`
		} `json:"ct"`
	}
	var right int
	return json.Unmarshal(match.Left, &left) == nil && left.Ct.Key == "mark" &&
		json.Unmarshal(match.Right, &right) == nil && right == mark
}

func queue_flags(raw json.RawMessage) []string {
	var flag string
	if json.Unmarshal(raw, &flag) == nil {
		return []string{flag}
	}
	var flags []string
	if json.Unmarshal(raw, &flags) != nil {
		return nil
	}
	return flags
}

func (rules NftForwardRules) in_order() bool {
	if len(rules.managed) != len(forward_rule_order) {
		return false
	}
	for i, rule := range rules.managed {
		if !rule.canonical || rule.kind != forward_rule_order[i] {
			return false
		}
	}
	return true
}

func (rules NftForwardRules) delete_commands() []NftCommand {
	commands := make([]NftCommand, 0, len(rules.managed))
	for _, rule := range rules.managed {
		commands = append(commands, NftCommand{"delete": {"rule": NftRule{
			Family: NFT_FAMILY, Table: NFT_TABLE, Chain: NFT_CHAIN, Handle: rule.rule.Handle,
		}}})
	}
	return commands
}

func (m *NFTablesManager) forward_rule(kind NftRuleKind) NftRule {
	rule := NftRule{Family: NFT_FAMILY, Table: NFT_TABLE, Chain: NFT_CHAIN}
	rule.Expr = append(rule.Expr, json.RawMessage(fmt.Sprintf(`{"match":{"op":"==","left":{"meta":{"key":%q}},"right":%q}}`, kind.direction, NFT_BRIDGE)))
	if kind.action == NFT_QUEUE {
		rule.Expr = append(rule.Expr, json.RawMessage(fmt.Sprintf(`{"queue":{"num":%d,"flags":["bypass"]}}`, m.queue_num)))
		return rule
	}
	mark := NFT_MARK_ACCEPT
	if kind.action == NFT_DROP {
		mark = NFT_MARK_DROP
	}
	rule.Expr = append(rule.Expr,
		json.RawMessage(fmt.Sprintf(`{"match":{"op":"==","left":{"ct":{"key":"mark"}},"right":%d}}`, mark)),
		json.RawMessage(fmt.Sprintf(`{%q:null}`, kind.action)),
	)
	return rule
}

func place_rule(rule NftRule, position uint64) NftCommand {
	rule.Handle = position
	if position == 0 {
		return NftCommand{"add": {"rule": rule}}
	}
	return NftCommand{"insert": {"rule": rule}}
}

func apply_nft_commands(commands []NftCommand) error {
	if len(commands) == 0 {
		return nil
	}
	data, err := json.Marshal(map[string][]NftCommand{"nftables": commands})
	if err != nil {
		return err
	}
	cmd := exec.Command("nft", "-j", "-f", "-")
	cmd.Stdin = bytes.NewReader(data)
	return cmd.Run()
}

func (m *NFTablesManager) CheckNFQueueSupport() error {
	cmd := exec.Command("nft", "-v")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nftables 不可用: %v", err)
	}

	cmd = exec.Command("lsmod")
	output, err := cmd.Output()
	if err != nil {
		logger.Warn("无法检查内核模块: %v", err)
		return nil
	}

	if !strings.Contains(string(output), "nfnetlink_queue") {
		logger.Warn("nfnetlink_queue 内核模块未加载，尝试加载...")
		cmd = exec.Command("modprobe", "nfnetlink_queue")
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("加载 nfnetlink_queue 模块失败: %v", err)
		}
		logger.OK("nfnetlink_queue 模块已加载")
	}

	return nil
}
