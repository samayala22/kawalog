// Interactive mode: kawalog without arguments reads commands at a prompt, such as grid ls.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
)

// shell runs each line as its own kawalog process, so a failed or interrupted command does not end the prompt.
func shell() error {
	program, err := os.Executable()
	if err != nil {
		return err
	}
	folder, err := os.Getwd()
	if err != nil {
		return err
	}
	signal.Notify(make(chan os.Signal, 1), os.Interrupt) // Ctrl+C only stops the running command, which receives it too
	fmt.Println("Type a command, such as grid ls. Type help to see the commands, or exit to leave.")
	fmt.Println("Current folder:", folder)
	lines := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("kawalog> ")
		if !lines.Scan() {
			fmt.Println()
			return lines.Err()
		}
		args, err := splitLine(lines.Text())
		if err != nil {
			fmt.Println(err)
			continue
		}
		if len(args) > 0 && args[0] == "kawalog" { // typed out of habit, or pasted
			args = args[1:]
		}
		if len(args) == 0 {
			continue
		}
		switch args[0] {
		case "exit", "quit":
			return nil
		case "help":
			args = append(args[1:], "--help") // help, or help grid pull
		}
		command := exec.Command(program, args...)
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
		err = command.Run()
		var failed *exec.ExitError // the command has shown its error
		if err != nil && !errors.As(err, &failed) {
			return err
		}
	}
}

// splitLine cuts a line at its spaces. Text between " or ' stays together. A backslash is an ordinary character, since it
// separates the folders on Windows.
func splitLine(line string) ([]string, error) {
	var args []string
	var arg strings.Builder
	inArg := false
	quote := rune(0) // the open quote, 0 outside of quotes
	for _, c := range line {
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case quote != 0:
			arg.WriteRune(c)
		case c == '"' || c == '\'':
			quote = c
			inArg = true
		case c == ' ' || c == '\t':
			if inArg {
				args = append(args, arg.String())
			}
			arg.Reset()
			inArg = false
		default:
			arg.WriteRune(c)
			inArg = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("a quote %c is not closed", quote)
	}
	if inArg {
		args = append(args, arg.String())
	}
	return args, nil
}
