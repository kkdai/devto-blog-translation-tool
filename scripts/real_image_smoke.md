# 真實圖片煙霧測試（issue #20，本機、不發布、不上傳 GCS）

目的：用真實 Gemini key 只跑「圖片翻譯段」，檢查高密度截圖是否保留原圖、低密度圖是否正確重畫，並記錄耗時。

## 原則
- key 只放在 shell 環境變數，**不要**寫進檔案、不要 commit。
- 不設定任何 GCS 設定 → 沒有可上傳的 bucket；本流程不得呼叫 dev.to 發布。
- 結果輸出到本機檔案，肉眼檢查。

## 步驟
1. 準備 2~3 張測試圖，放在本機並用臨時 HTTP 伺服器提供：
   - 高密度終端機截圖（例如 Herdr 五 pane，約 400 中文字）
   - 低密度架構圖/流程圖（中文 < 30 字）
   - 一張無中文圖
   ```bash
   mkdir -p /tmp/smoke_imgs && cp <你的圖片> /tmp/smoke_imgs/
   (cd /tmp/smoke_imgs && python3 -m http.server 8765) &
   ```
2. 寫一份只含圖片的 markdown（URL 指向 `http://127.0.0.1:8765/xxx.png`）。
3. 以 Go 小程式或 `go test` 風格呼叫 `images.NewProcessor(...)`，uploader 用「寫到本機目錄」的假 Uploader（把 bytes 存成檔案、回傳 `file://` 路徑），**不要使用 GCS uploader**。
4. 用環境變數執行（key 由你手動帶入）：
   ```bash
   export GEMINI_API_KEY=...            # 不要留在檔案
   # 預設行為：密度/類型自動保留原圖
   go run ./your-smoke-main.go
   # 關閉密度跳過，觀察舊行為與品質差異
   IMAGE_SKIP_DENSE=0 IMAGE_MAX_CHINESE_CHARS=0 go run ./your-smoke-main.go
   ```
5. 紀錄（貼回 issue #20 驗收）：
   | 圖片 | 類型/字數 | 結果（keep/replaced/failed） | 耗時 | 肉眼品質（亂字/裁切/改寫） |
   |---|---|---|---|---|
6. 預期：
   - 終端機截圖 → `Skipped dense/screenshot`，log 說明原因，原圖保留，無生成呼叫。
   - 架構圖 → replaced，且 Stats 無 Failed。
   - 單張耗時 ≤ 總重試時間上限（預設約 5 分鐘）。
   - 任何驗證回報亂字/裁切 → 保留原圖（不可出現已知瑕疵的新圖）。
7. 清理：`kill %1`（關掉臨時伺服器）、`rm -rf /tmp/smoke_imgs` 與本機輸出。

> IMAGE_SKIP_DENSE 等變數名稱以 coder 最終實作與 README 為準。
