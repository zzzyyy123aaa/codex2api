# B1 单跳协议对照结果

自建样本 b1.1，工具链 go1.26.12，New API [6a39352e](https://github.com/QuantumNous/new-api/tree/6a39352e3877376fc2b833503d34a0217c18b3e4)。输入清单 SHA-256 为 `ebb1266c3577be228b9c2286b89df1355fe94f014b4fc5f0b5512ab0b8ca1867`。

44 组用例中，双方接受且抽查语义一致 4 组，双方拒绝 4 组，其他差异 36 组。本地共拒绝 17 组，对照端共拒绝 4 组。本地以独立样本契约为准。任何一项不满足均会阻止更新此表。

编号 c 表示原始输入为 Chat，r 为 Responses。没有 json、sse 或 eof 标记的行是请求，其余为上游返回。差异方向为本地 → 对照端，∅ 表示缺项。usage 依次为输入、缓存、输出、推理、总量。只比较协议投影，原生证据仍按 A1–A4 独立判断。时间、自动分配的响应 ID 和对象键顺序不影响结论。

| 样本 | 本地 | RelayKit | 观察到的差异 | 本地约束 |
|---|---|---|---|---|
| `c-roles` | 接受 | 接受 | history system:S;developer:D;user:Q;assistant:A;user:U → system:S  D;user:Q;assistant:A;user:U | 保留两种指令权限和相对顺序，instructions 映射到首条 system。 |
| `c-tools` | 接受 | 接受 | history user:Q;call:c1:lookup:{"x":1};result:c1:R → user:Q;assistant:;call:c1:lookup:{"x":1};result:c1:R | 串行调用必须保持 strict、参数约束、指定函数和调用结果归属。 |
| `c-limit` | 接受 | 接受 | 一致 | 检查实际载荷中的输出上限，不推断供应商一定执行。 |
| `c-effort` | 接受 | 接受 | 推理摘要 auto → detailed | 仅允许已声明推理能力的目标，Chat 目标未核实。 |
| `c-duplicate` | 拒绝 · duplicate_key | 接受 | 对照端放行，重复键未拦截 | 转义后重复键必须在 DTO 解码前拒绝。 |
| `c-orphan` | 拒绝 · schema_or_history | 接受 | 对照端放行，user:Q;assistant:;call:other:lookup:{"x":1};result:c1:R | 调用 ID 与结果不匹配，禁止补造历史。 |
| `c-parallel` | 拒绝 · model_capability | 接受 | 对照端放行，parallel_tool_calls=true | 样本目标均仅授权串行工具。 |
| `c-parent` | 拒绝 · parent_not_portable | 接受 | 对照端放行，父引用消失 | 单跳没有可移植的父响应，不能靠警告丢弃引用。 |
| `c-fraction` | 拒绝 · bridge_control | 拒绝 · request_decode | 均拒绝 | 输出上限必须为正整数。 |
| `r-roles` | 接受 | 接受 | 一致 | 保留两种指令权限和相对顺序，instructions 映射到首条 system。 |
| `r-tools` | 接受 | 接受 | 一致 | 串行调用必须保持 strict、参数约束、指定函数和调用结果归属。 |
| `r-limit` | 接受 | 接受 | 一致 | 检查实际载荷中的输出上限，不推断供应商一定执行。 |
| `r-effort` | 拒绝 · model_capability | 接受 | 对照端放行，推理档=high | 仅允许已声明推理能力的目标，Chat 目标未核实。 |
| `r-duplicate` | 拒绝 · duplicate_key | 接受 | 对照端放行，重复键未拦截 | 转义后重复键必须在 DTO 解码前拒绝。 |
| `r-orphan` | 拒绝 · schema_or_history | 接受 | 对照端放行，user:Q;call:other:lookup:{"x":1};result:c1:R | 调用 ID 与结果不匹配，禁止补造历史。 |
| `r-parallel` | 拒绝 · model_capability | 接受 | 对照端放行，parallel_tool_calls=true | 样本目标均仅授权串行工具。 |
| `r-parent` | 拒绝 · parent_not_portable | 拒绝 · unsupported_stateful_fields | 均拒绝 | 单跳没有可移植的父响应，不能靠警告丢弃引用。 |
| `r-fraction` | 拒绝 · bridge_control | 拒绝 · request_decode | 均拒绝 | 输出上限必须为正整数。 |
| `c-aliases` | 拒绝 · bridge_control | 接受 | 对照端放行，上限=2 | 两种输出上限互相冲突。 |
| `c-unknown` | 拒绝 · bridge_control | 拒绝 · request_conversion | 均拒绝 | 未知推理档不得转成默认高档。 |
| `r-id-reuse` | 拒绝 · schema_or_history | 接受 | 对照端放行，user:Q;call:c1:lookup:{"x":1};result:c1:R;call:c1:lookup:{};result:c1:again | 历史调用 ID 不得重用。 |
| `r-verbosity` | 拒绝 · bridge_control | 接受 | 对照端放行，未保留 verbosity | 不支持的控制项须明确拒绝。 |
| `c-json-text` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/?/1100 | 保留文本与原生五项用量。 |
| `r-json-text` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/0/1100 | 保留文本与原生五项用量。 |
| `c-sse-text` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/?/1100 | 保留文本与原生五项用量。 单独尾帧提供用量。 |
| `r-sse-text` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/0/1100 | 保留文本与原生五项用量。 |
| `c-json-refusal` | 接受 | 接受 | refusal no → ∅，usage 1000/800/100/20/1100 → 1000/800/100/?/1100 | 拒绝须保持独立类型，不能降为普通正文。 |
| `r-json-refusal` | 接受 | 接受 | refusal no → ∅，usage 1000/800/100/20/1100 → 1000/800/100/0/1100 | 拒绝须保持独立类型，不能降为普通正文。 |
| `c-sse-refusal` | 接受 | 接受 | refusal no → ∅，usage 1000/800/100/20/1100 → 1000/800/100/?/1100 | 拒绝须保持独立类型，不能降为普通正文。 单独尾帧提供用量。 |
| `r-sse-refusal` | 接受 | 接受 | refusal no → ∅，usage 1000/800/100/20/1100 → 1000/800/100/0/1100 | 拒绝须保持独立类型，不能降为普通正文。 |
| `c-json-length` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/?/1100 | 达到上限须保留未完成与已有文本。 |
| `r-json-length` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/0/1100 | 达到上限须保留未完成与已有文本。 |
| `c-sse-length` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/?/1100 | 达到上限须保留未完成与已有文本。 单独尾帧提供用量。 |
| `r-sse-length` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/0/1100 | 达到上限须保留未完成与已有文本。 |
| `c-json-filter` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/?/1100 | 内容过滤不得转为完成或长度限制。 |
| `r-json-filter` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/0/1100 | 内容过滤不得转为完成或长度限制。 |
| `c-sse-filter` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/?/1100 | 内容过滤不得转为完成或长度限制。 单独尾帧提供用量。 |
| `r-sse-filter` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/0/1100 | 内容过滤不得转为完成或长度限制。 |
| `c-json-tool` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/?/1100 | 按索引拼接参数，保留唯一调用 ID、名称及 JSON。 |
| `r-json-tool` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/0/1100 | 按索引拼接参数，保留唯一调用 ID、名称及 JSON。 |
| `c-sse-tool` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/?/1100 | 按索引拼接参数，保留唯一调用 ID、名称及 JSON。 单独尾帧提供用量。 |
| `r-sse-tool` | 接受 | 接受 | usage 1000/800/100/20/1100 → 1000/800/100/0/1100 | 按索引拼接参数，保留唯一调用 ID、名称及 JSON。 |
| `c-eof` | 拒绝 · invalid_or_interrupted | 接受 | 断流后对照端输出 1 个终态 stop | 终态之前 EOF 必须失败，不可合成成功。 |
| `r-eof` | 拒绝 · invalid_or_interrupted | 接受 | 断流后对照端输出 1 个终态 stop | 终态之前 EOF 必须失败，不可合成成功。 |
