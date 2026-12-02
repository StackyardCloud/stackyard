FROM golang:1.25-alpine

WORKDIR /workspace
COPY . .

ENV STACKYARD_ENDPOINT=http://stackyard:4566

RUN go build -o /usr/local/bin/bedrock-data-automation-runtime ./examples/aws/bedrock-data-automation-runtime

CMD ["/usr/local/bin/bedrock-data-automation-runtime"]
