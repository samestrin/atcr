- First-run fixes: the README quickstart and the CI examples no longer chain
  `atcr review &&` into the report (review exits 1 on a HIGH+ finding, so the
  report/SARIF was never written); `atcr quickstart` writes `thinking: off`
  (`thinking_style: glm`) for GLM agents so they no longer burn the output cap
  on reasoning; the markdown report shows quotes, `>` and `&` as written
  instead of HTML entities (`<` and backticks stay escaped). (issue 10375)
