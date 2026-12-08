## Editor in terminal

A simple, cross-platform code editor inspired by the [`Build Your Own Text Editor` guide](https://viewsourcecode.org/snaptoken/kilo/index.html). Currently, only English text input is supported.

The project uses the Go standard library and the [official sub-repository](https://pkg.go.dev/golang.org/x/term) for working with terminal and console.

### Screenshot of the code editor

![edith_screenshot](assets/screenshot.png)

### Run application

```sh
go run .
```

### Build app

```sh
go build .
```

**Usage example:**

```sh
./edith
```

```sh
./edith main.go
```
