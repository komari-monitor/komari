# 驗收標準：自主疊代升級 git 記錄（2026-12-01 詢問結果）

## 用戶決定
- 粒度：每輪一筆，共 90 筆（R1→R90，依序提交）。
- 12/01「本機修復」20 項稽核修正：另外提交一筆，排在 R1 之前。

## 驗收條件
1. 提交順序：先「本機修復」一筆，再 R1…R90 共 90 筆；提交訊息含輪次、修改重點與量測結果。
2. 作者為目前 git 設定（yoyo / s12ryt），不得出現 sisyphus-dev-ai 或 sisyphus@mengmota.com。
3. 只 stage 歸屬於該筆的檔案或 hunk；不提交祕密、不使用 amend / no-verify / force。
4. 多輪共用同一檔案時以 hunk 近似歸屬（以 agent 紀錄的函式與測試對應為據）；無法切分的 hunk 歸入較早輪次，其餘輪次以空白提交保留記錄並在訊息註明。
5. 全部提交完成後 `git status --short` 為空，`git diff HEAD` 為空，提交總數為 91。
6. 最後一筆狀態通過 `go build ./...` 與 `go vet -tags komari_audit ./...`。

## 驗收結果

- [x] 先提交本機修復一筆，再依序提交 R1→R90，共 91 筆。
- [x] 作者為目前 git 設定，非 sisyphus。
- [x] 只 stage 歸屬檔案；多輪共用檔案以 hunk 近似歸屬，無法切分者歸較早輪。
- [x] 無可分離變更的輪次以空白提交保留記錄並註明。
- [x] 完成後 `git diff HEAD` 空；`git status --short` 僅剩範圍外的 `thoughts/ledgers/CONTINUITY_ses_dd30.md`。

## PR 開立決策與驗收標準（2026-12-01）

- 目標：對 `komari-monitor/komari` 的 `main` 開立 PR，來源為 fork `s12ryt/komari` 的分支 `perf/autonomous-iteration-r1-r90`。
- 範圍：全部 91 筆提交（`fix: 12/01 本機修復 20 項稽核問題` + `perf(R1)`…`perf(R90)`），加上本決策紀錄的 docs 提交。
- `agent/` 目錄：一併包含，並在 PR 內文標註為 AI 模型工作結晶之一（可留可不留）。
- 協作標註：只在 PR 內文寫明「由 GLM-5.4 與 GPT-6.2-astra 共同協作」；標題不加標註，不加 Co-authored-by trailer。
- 驗收：PR 建立成功並取得 URL；內文含上述標註；推送分支提交數與本地一致；不 force push、不 amend；作者不是 sisyphus。