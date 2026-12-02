FROM golang:1.25-alpine

WORKDIR /workspace
COPY . .

ENV STACKYARD_ENDPOINT=http://stackyard:4566

RUN go build -o /usr/local/bin/workmail-message-flow ./examples/aws/workmail-message-flow

CMD ["/usr/local/bin/workmail-message-flow"]
