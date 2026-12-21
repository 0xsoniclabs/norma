# Dockerfile for the Norma R report renderer. Norma builds it on first use from
# this file, which it embeds; `go run ./driver/norma build` rebuilds it.
#
# rocker/tidyverse already includes R, rmarkdown, knitr, pandoc, and the full
# tidyverse (including lubridate). Only `slider` needs to be added on top.
#
# rocker/tidyverse is published for linux/amd64 only. Pinning the platform lets
# other machines, such as Macs with Apple silicon, build it and run it under
# emulation.
FROM --platform=linux/amd64 rocker/tidyverse:4.4

RUN Rscript -e "install.packages('slider', repos='https://cloud.r-project.org')"