package opengfw

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "nft" {
		os.Exit(run_nft_stub(os.Args[1:]))
	}
	remove_default_forwarding = func() error { return nil }
	os.Exit(m.Run())
}

func run_nft_stub(args []string) int {
	batch_path := os.Getenv("OPENGFW_TEST_NFT_BATCHES")
	switch {
	case slices.Equal(args, []string{"-j", "-a", "list", "ruleset"}):
		state := os.Getenv("OPENGFW_TEST_NFT_PREVIOUS")
		if _, err := os.Stat(batch_path); err == nil {
			state = os.Getenv("OPENGFW_TEST_NFT_CURRENT")
		}
		if state != "" {
			if _, err := fmt.Fprint(os.Stdout, state); err == nil {
				return 0
			}
		}
	case slices.Equal(args, []string{"-j", "-f", "-"}):
		batch, err := io.ReadAll(os.Stdin)
		if err != nil {
			return 1
		}
		file, err := os.OpenFile(batch_path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return 1
		}
		_, write_err := file.Write(append(batch, '\n'))
		close_err := file.Close()
		if write_err == nil && close_err == nil {
			return 0
		}
	}
	return 1
}

func Test_setup_and_rollback_commands(t *testing.T) {
	manager := NewNFTablesManager(100)
	table := NftTable{Family: "inet", Name: "opengfw"}
	chain := map[string]any{"family": "inet", "table": "opengfw", "name": "forward"}
	add_chain := map[string]any{
		"family": "inet", "table": "opengfw", "name": "forward", "type": "filter", "hook": "forward", "prio": 0,
	}
	delete_rule := func(handle uint64) NftCommand {
		return NftCommand{"delete": {"rule": NftRule{Family: "inet", Table: "opengfw", Chain: "forward", Handle: handle}}}
	}
	orders := []NftRuleKind{
		{NFT_INPUT, NFT_ACCEPT}, {NFT_INPUT, NFT_DROP}, {NFT_OUTPUT, NFT_ACCEPT},
		{NFT_OUTPUT, NFT_DROP}, {NFT_INPUT, NFT_QUEUE}, {NFT_OUTPUT, NFT_QUEUE},
	}
	old_queue := manager.forward_rule(NftRuleKind{NFT_OUTPUT, NFT_QUEUE})
	old_queue.Handle = 11
	old_queue.Comment = "原队列规则"
	old_accept := manager.forward_rule(NftRuleKind{NFT_INPUT, NFT_ACCEPT})
	old_accept.Handle = 19
	unmanaged := NftRule{Family: "inet", Table: "opengfw", Chain: "forward", Handle: 17}
	previous_rules := []NftRule{old_queue, unmanaged, old_accept}
	current_rules := make([]NftRule, 0, len(orders)+1)
	var rollback_rules []NftCommand
	for i, kind := range orders {
		rule := manager.forward_rule(kind)
		rule.Handle = uint64(21 + i)
		current_rules = append(current_rules, rule)
		rollback_rules = append(rollback_rules, delete_rule(rule.Handle))
	}
	current_rules = append(current_rules, unmanaged)
	old_queue.Handle = 17
	old_accept.Handle = 0
	rollback_rules = append(rollback_rules, NftCommand{"insert": {"rule": old_queue}}, NftCommand{"add": {"rule": old_accept}})
	encode_rules := func(rules []NftRule) string {
		t.Helper()
		entries := make([]map[string]NftRule, 0, len(rules))
		for _, rule := range rules {
			entries = append(entries, map[string]NftRule{"rule": rule})
		}
		data, err := json.Marshal(map[string][]map[string]NftRule{"nftables": entries})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, test_case := range []struct {
		name         string
		previous     string
		current      string
		setup_prefix []NftCommand
		position     uint64
		setup_delete []NftCommand
		rollback     []NftCommand
	}{
		{
			name:         "原表不存在",
			previous:     `{"nftables":[]}`,
			setup_prefix: []NftCommand{{"add": {"table": table}}, {"add": {"chain": add_chain}}},
			rollback:     []NftCommand{{"delete": {"table": table}}},
		},
		{
			name:         "原链不存在",
			previous:     `{"nftables":[{"table":{"family":"inet","name":"opengfw"}}]}`,
			setup_prefix: []NftCommand{{"add": {"chain": add_chain}}},
			rollback:     []NftCommand{{"delete": {"chain": chain}}},
		},
		{
			name:         "原表与原链存在",
			previous:     encode_rules(previous_rules),
			current:      encode_rules(current_rules),
			position:     11,
			setup_delete: []NftCommand{delete_rule(11), delete_rule(19)},
			rollback:     rollback_rules,
		},
	} {
		t.Run(test_case.name, func(t *testing.T) {
			dir := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(executable, filepath.Join(dir, "nft")); err != nil {
				t.Fatal(err)
			}
			batch_path := filepath.Join(dir, "batches")
			t.Setenv("PATH", dir)
			t.Setenv("OPENGFW_TEST_NFT_BATCHES", batch_path)
			t.Setenv("OPENGFW_TEST_NFT_PREVIOUS", test_case.previous)
			t.Setenv("OPENGFW_TEST_NFT_CURRENT", test_case.current)
			if err := manager.Setup(); err == nil || !strings.HasPrefix(err.Error(), "导出防火墙规则失败") || strings.Contains(err.Error(), "回滚防火墙转发规则失败") {
				t.Fatalf("预期写盘失败并成功回滚: %v", err)
			}
			data, err := os.ReadFile(batch_path)
			if err != nil {
				t.Fatal(err)
			}
			batches := bytes.Split(bytes.TrimSpace(data), []byte{'\n'})
			if len(batches) != 2 {
				t.Fatalf("预期设置与回滚各提交一个批次，实际批次数量为 %d", len(batches))
			}
			setup := slices.Clone(test_case.setup_prefix)
			operation := "add"
			if test_case.position != 0 {
				operation = "insert"
			}
			for _, kind := range orders {
				rule := manager.forward_rule(kind)
				rule.Handle = test_case.position
				setup = append(setup, NftCommand{operation: {"rule": rule}})
			}
			setup = append(setup, test_case.setup_delete...)
			for i, commands := range [][]NftCommand{setup, test_case.rollback} {
				want, err := json.Marshal(map[string][]NftCommand{"nftables": commands})
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(batches[i], want) {
					t.Errorf("第 %d 个命令批次错误\n实际 %s\n预期 %s", i+1, batches[i], want)
				}
			}
		})
	}
}

func Test_forward_rule_matching(t *testing.T) {
	rule := func(family, table, chain, direction, op, bridge, action string, handle uint64) string {
		return fmt.Sprintf(`{"rule":{"family":%q,"table":%q,"chain":%q,"handle":%d,"expr":[{"match":{"op":%q,"left":{"meta":{"key":%q}},"right":%q}},%s]}}`,
			family, table, chain, handle, op, direction, bridge, action)
	}
	queue := `{"queue":{"num":100,"flags":"bypass"}}`
	accept := `{"match":{"op":"==","left":{"ct":{"key":"mark"}},"right":1001}},{"accept":null}`
	drop := `{"match":{"op":"==","left":{"ct":{"key":"mark"}},"right":1002}},{"drop":null}`
	entries := []string{
		rule("inet", "opengfw", "forward", "iifname", "==", "lxdbr0", queue, 1),
		rule("inet", "opengfw", "forward", "iifname", "==", "lxdbr0", `{"queue":{"num":100,"flags":["bypass","fanout"]}}`, 2),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr0", queue, 3),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr0", `{"queue":{"num":1000,"flags":"bypass"}}`, 4),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr00", queue, 5),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr0", `{"queue":{"num":100,"flags":"fanout"}}`, 6),
		rule("inet", "opengfw", "forward", "oifname", "!=", "lxdbr0", queue, 7),
		rule("inet", "opengfw", "input", "oifname", "==", "lxdbr0", queue, 8),
		rule("inet", "lxdfilter", "forward", "oifname", "==", "lxdbr0", queue, 9),
		rule("ip", "opengfw", "forward", "oifname", "==", "lxdbr0", queue, 10),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr0", `{"queue":{"num":{"range":[100,101]},"flags":"bypass"}}`, 11),
		rule("inet", "opengfw", "forward", "iifname", "==", "lxdbr0", accept, 12),
		rule("inet", "opengfw", "forward", "iifname", "==", "lxdbr0", drop, 13),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr0", accept, 14),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr0", drop, 15),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr0", strings.Replace(drop, "1002", "1001", 1), 16),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr0", strings.Replace(accept, "==", "!=", 1), 17),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr0", strings.Replace(drop, `"ct"`, `"meta"`, 1), 18),
		rule("inet", "opengfw", "forward", "oifname", "==", "lxdbr0", `{"counter":null},`+accept, 19),
	}
	rules, err := parse_forward_rules([]byte(`{"nftables":[`+strings.Join(entries, ",")+`]}`), 100)
	if err != nil {
		t.Fatal(err)
	}
	var handles, next_handles []uint64
	var kinds []NftRuleKind
	for _, managed := range rules.managed {
		handles = append(handles, managed.rule.Handle)
		next_handles = append(next_handles, managed.next_handle)
		kinds = append(kinds, managed.kind)
	}
	want_kinds := []NftRuleKind{
		{NFT_INPUT, NFT_QUEUE}, {NFT_INPUT, NFT_QUEUE}, {NFT_OUTPUT, NFT_QUEUE},
		{NFT_INPUT, NFT_ACCEPT}, {NFT_INPUT, NFT_DROP}, {NFT_OUTPUT, NFT_ACCEPT}, {NFT_OUTPUT, NFT_DROP},
	}
	if !rules.table_exists || !rules.chain_exists || rules.in_order() || !slices.Equal(kinds, want_kinds) ||
		!slices.Equal(handles, []uint64{1, 2, 3, 12, 13, 14, 15}) ||
		!slices.Equal(next_handles, []uint64{4, 4, 4, 16, 16, 16, 16}) {
		t.Fatalf("规则匹配结果错误: %+v", rules)
	}
	var deleted []uint64
	for _, command := range rules.delete_commands() {
		deleted = append(deleted, command["delete"]["rule"].(NftRule).Handle)
	}
	if !slices.Equal(deleted, handles) {
		t.Fatalf("清理句柄错误: %v", deleted)
	}
	if _, err := parse_forward_rules([]byte(`{"nftables":[`+rule("inet", "opengfw", "forward", "iifname", "==", "lxdbr0", accept, 0)+`]}`), 100); err == nil {
		t.Fatal("匹配规则缺少句柄时应返回错误")
	}
}

func Test_forward_rule_order(t *testing.T) {
	manager := NewNFTablesManager(100)
	var entries []map[string]NftRule
	for i, kind := range forward_rule_order {
		rule := manager.forward_rule(kind)
		rule.Handle = uint64(i + 1)
		entries = append(entries, map[string]NftRule{"rule": rule})
	}
	parse := func() NftForwardRules {
		t.Helper()
		output, err := json.Marshal(map[string][]map[string]NftRule{"nftables": entries})
		if err != nil {
			t.Fatal(err)
		}
		rules, err := parse_forward_rules(output, 100)
		if err != nil {
			t.Fatal(err)
		}
		return rules
	}
	rules := parse()
	want := []NftRuleKind{
		{NFT_INPUT, NFT_ACCEPT}, {NFT_INPUT, NFT_DROP}, {NFT_OUTPUT, NFT_ACCEPT},
		{NFT_OUTPUT, NFT_DROP}, {NFT_INPUT, NFT_QUEUE}, {NFT_OUTPUT, NFT_QUEUE},
	}
	var actual []NftRuleKind
	for _, rule := range rules.managed {
		actual = append(actual, rule.kind)
	}
	if !rules.in_order() || !slices.Equal(actual, want) {
		t.Fatalf("规则顺序错误: %+v", rules.managed)
	}
	entries[0], entries[4] = entries[4], entries[0]
	if parse().in_order() {
		t.Fatal("队列在连接标记规则之前时应重建规则")
	}
}

func Test_forward_rules_empty_or_invalid(t *testing.T) {
	rules, err := parse_forward_rules([]byte(`{"nftables":[{"chain":{"family":"inet","table":"opengfw","name":"forward"}}]}`), 100)
	if err != nil || !rules.chain_exists || !rules.table_exists || len(rules.managed) != 0 {
		t.Fatalf("空链识别失败: %+v %v", rules, err)
	}
	rules, err = parse_forward_rules([]byte(`{"nftables":[]}`), 100)
	if err != nil || rules.chain_exists || rules.table_exists || len(rules.managed) != 0 {
		t.Fatalf("缺失链识别失败: %+v %v", rules, err)
	}
	if _, err := parse_forward_rules([]byte(`{}`), 100); err == nil {
		t.Fatal("无效查询结果应返回错误")
	}
}

func Test_engine_table_matching(t *testing.T) {
	output := []byte(`{"nftables":[{"table":{"family":"inet","name":"opengfw"}},{"table":{"family":"inet","name":"opengfw_internal_extra"}},{"table":{"family":"ip","name":"opengfw_internal"}}]}`)
	if exists, err := parse_engine_table(output); err != nil || exists {
		t.Fatalf("其他表不应匹配占位表: %v %v", exists, err)
	}
	output = []byte(`{"nftables":[{"table":{"family":"inet","name":"opengfw_internal"}}]}`)
	if exists, err := parse_engine_table(output); err != nil || !exists {
		t.Fatalf("占位表识别失败: %v %v", exists, err)
	}
	if _, err := parse_engine_table([]byte(`{}`)); err == nil {
		t.Fatal("无效表查询结果应返回错误")
	}
}
