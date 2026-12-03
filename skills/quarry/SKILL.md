---
name: quarry
description: Search the web, news, or papers and read pages from the shell with the quarry CLI. Pages land on disk as markdown, and a question names the lines likeliest to answer it. Use for web searches, finding papers, reading pages, several pages at once, or a set number of results.
---

    quarry -s <query>               search the web
    quarry -s=news <query>          search one kind: news, company, people
    quarry -p <query>               search papers
    quarry -f <url>... [question]   save pages as markdown, naming the lines
                                    likeliest to answer the question
      -n <count>                    results (default 8)
      -t <since>                    published since 2026-03 or 30d; a span, 2024..2025
      -d <site>, -d -<site>         only, or never, this site

Write plain words describing the page you want; quotes hint at exact phrases. Repeat -s with other wordings or parts of one need for a slower, deeper search that returns one list. The lines named are a ranking, not a verdict: read them first, then search the file.
