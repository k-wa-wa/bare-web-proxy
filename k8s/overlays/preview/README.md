# preview 環境

open な PR 1本につき 1環境を `bare-web-proxy-pr-<N>` namespace に自動で立ち上げる。
PR を立てれば生え、close/merge すれば namespace ごと消える。

- URL: `https://bwproxy-pr-<N>.wpcapp.net`

![prod / preview 比較](./preview-vs-prod.drawio.svg)

## 運用上の注意

- 外部フォークからの PR には手動で `preview` ラベルを付与しない。`.github/workflows/auto-preview-label.yml` は `pull_request` トリガーで動作するため、外部フォークからの PR では書き込みトークンが付与されずジョブがスキップされる。手動で `preview` ラベルを付与すると、その後の追加 push（`synchronize`）でもラベルの自動解除が行われず、Argo CD の preview 環境が信頼していない変更を同期対象にし続ける。
- コンフリクト中の PR は `preview` ラベルが自動で外れない。`pull_request` トリガーは PR にマージコンフリクトがあると起動しない（GitHub の仕様）ため、コンフリクト状態の PR に追加 push（`synchronize`）が行われてもワークフローが動かず、その間 Argo CD の preview 環境が信頼していない head を同期し続ける。
