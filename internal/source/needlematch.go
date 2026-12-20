package source

// needle 预筛的多模式匹配器（Aho-Corasick，带出现次数统计）。
//
// 预筛要回答两个问题：
//  1. 窗口里有没有出现某条规则的任一 needle（决定这条规则要不要跑）；
//  2. 某个变体的字面前缀在窗口里出现了多少次（决定这条正则要做多少次尝试）。
//
// 旧的逐条 strings.Contains 是 O(needle 数 × 窗口长度)：全部规则加起来 43 条 needle，
// 意味着每个 1MiB 窗口要扫 43 遍。自动机一遍扫完，还能顺带数出每个模式的出现次数。
//
// 判定口径与旧实现逐条 strings.Contains 完全一致：needle 必须在窗口里出现
//（只看出现与否，不看位置——位置由各规则自己的正则去找）。
//
// 预筛只影响快慢，不影响检出结果：任何一次命中都蕴含其中至少一个 needle 出现，
// 所以这条预筛不会漏报。

// needleMatcher 是多模式匹配器：一次扫描得出每个模式在文本里出现了多少次。
type needleMatcher struct {
	// trans 是 goto 表，按状态平铺（trans[state*256+byte] 是下一状态）。
	// 构造时已按 BFS 补全失败转移，扫描时不需要再查 fail 指针。
	trans []uint16
	// fail 是失败指针：状态的最长真后缀对应的状态。
	fail []int32
	// order 是 BFS 顺序（不含根）。出现次数沿失败指针向上累加时，
	// 必须按它倒序处理：深的先算完，浅的再汇总。
	order []int32
	// cnt 是每个状态的出现次数。扫描时按到达的状态累加，扫完再把子状态的
	// 次加给父状态——这样每个模式终止状态上的计数就是该模式的出现次数。
	cnt []int32
	// terminal[i] 是第 i 个模式的终止状态。
	terminal []int32
}

// buildNeedleMatcher 把模式编成一台自动机。相同字符串共用一个终止状态。
func buildNeedleMatcher(patterns []string) *needleMatcher {
	type node struct {
		children map[byte]int
	}
	nodes := []node{{children: map[byte]int{}}}
	terminal := make([]int32, len(patterns))
	for i, p := range patterns {
		cur := 0
		for j := 0; j < len(p); j++ {
			c := p[j]
			next, ok := nodes[cur].children[c]
			if !ok {
				nodes = append(nodes, node{children: map[byte]int{}})
				next = len(nodes) - 1
				nodes[cur].children[c] = next
			}
			cur = next
		}
		terminal[i] = int32(cur)
	}

	m := &needleMatcher{
		trans:    make([]uint16, len(nodes)*256),
		fail:     make([]int32, len(nodes)),
		cnt:      make([]int32, len(nodes)),
		terminal: terminal,
	}
	queue := make([]int32, 0, len(nodes))
	for c, child := range nodes[0].children {
		m.trans[int(c)] = uint16(child)
		m.fail[child] = 0
		queue = append(queue, int32(child))
	}
	for head := 0; head < len(queue); head++ {
		s := queue[head]
		f := m.fail[s]
		for c, child := range nodes[s].children {
			m.fail[child] = int32(m.trans[int(f)*256+int(c)])
			m.trans[int(s)*256+int(c)] = uint16(child)
			queue = append(queue, int32(child))
		}
		for c := 0; c < 256; c++ {
			if _, ok := nodes[s].children[byte(c)]; !ok {
				m.trans[int(s)*256+c] = m.trans[int(f)*256+c]
			}
		}
	}
	m.order = queue
	return m
}

// countMatches 扫描文本，返回每个模式的出现次数。
//
// 出现次数用来估算正则的「尝试」次数：有字面前缀的正则会从前缀的每次出现处
// 尝试匹配一次，前缀出现 N 次就是 N 次尝试。这是密集 needle 语料的主要成本，
// 只按字节计费看不出来（扫过的字节数一样，尝试次数差很多）。
func (m *needleMatcher) countMatches(text string) []int32 {
	for i := range m.cnt {
		m.cnt[i] = 0
	}
	state := int32(0)
	for i := 0; i < len(text); i++ {
		state = int32(m.trans[int(state)*256+int(text[i])])
		m.cnt[state]++
	}
	// 沿失败指针把子状态的次数汇总到父状态：BFS 倒序保证深的状态先算完。
	for i := len(m.order) - 1; i >= 0; i-- {
		s := m.order[i]
		m.cnt[m.fail[s]] += m.cnt[s]
	}
	res := make([]int32, len(m.terminal))
	for i, st := range m.terminal {
		res[i] = m.cnt[st]
	}
	return res
}
