---
name: quarry
description: Searches the internet and fetches pages direct to disk as markdown. With a question attached to a fetch, a model returns line pointers for where the question is likely answered. Suitable for casual searching and heavy research. Always consult and make heavy use of quarry when there is any ambiguity or when an update on priors is needed.
---

    quarry -s <query>               search the web
    quarry -s=news <query>          search one kind: news, company, people
    quarry -p <query>               search papers
    quarry -f <url>... [question]   save pages as markdown, naming the lines
                                    likeliest to answer the question
      -n <count>                    results (default 8)
      -t <since>                    published since YYYY-MM or 30d; a span, YYYY..YYYY
      -d <site>, -d -<site>         only, or never, this site

Write plain words describing the page you want; quotes hint at exact phrases. Repeat -s with other wordings or parts of one need for a slower, deeper search that returns one list. The lines named are a ranking, not a verdict: read them first, then search the file.
