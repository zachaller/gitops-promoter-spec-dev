//! Lexer and parser of the template language (TPL-1).

#[derive(Clone, Debug)]
pub enum Node {
    Text(String),
    Action(Pipe),
    If { pipe: Pipe, list: Vec<Node>, else_list: Vec<Node> },
    With { pipe: Pipe, list: Vec<Node>, else_list: Vec<Node> },
    Range { pipe: Pipe, list: Vec<Node>, else_list: Vec<Node> },
    Break,
    Continue,
}

#[derive(Clone, Debug)]
pub struct Pipe {
    pub decls: Vec<String>,
    /// `=` instead of `:=`.
    pub assign: bool,
    pub cmds: Vec<Cmd>,
}

#[derive(Clone, Debug)]
pub struct Cmd {
    pub args: Vec<Arg>,
}

#[derive(Clone, Debug)]
pub enum Arg {
    Dot,
    Nil,
    Bool(bool),
    Int(i64),
    Float(f64),
    Str(String),
    /// `.A.B` (from dot).
    Field(Vec<String>),
    /// `$x.A.B` (`$` alone is the root).
    Var(String, Vec<String>),
    /// `(pipeline).A.B` or `ident.A` style chains.
    Chain(Box<Arg>, Vec<String>),
    Pipe(Box<Pipe>),
    /// A function name.
    Ident(String),
}

impl Arg {
    pub fn text(&self) -> String {
        match self {
            Arg::Dot => ".".into(),
            Arg::Nil => "nil".into(),
            Arg::Bool(b) => b.to_string(),
            Arg::Int(i) => i.to_string(),
            Arg::Float(f) => f.to_string(),
            Arg::Str(s) => crate::names::go_quote(s),
            Arg::Field(f) => f.iter().map(|x| format!(".{x}")).collect(),
            Arg::Var(n, f) => format!("{n}{}", f.iter().map(|x| format!(".{x}")).collect::<String>()),
            Arg::Chain(a, f) => format!("{}{}", a.text(), f.iter().map(|x| format!(".{x}")).collect::<String>()),
            Arg::Pipe(_) => "(...)".into(),
            Arg::Ident(n) => n.clone(),
        }
    }
}

#[derive(Clone, Debug, PartialEq)]
enum Tok {
    Ident(String),
    Field(String),
    Dot,
    Var(String),
    Str(String),
    Num(String),
    Char(char),
    LParen,
    RParen,
    Pipe,
    Declare,
    Assign,
    Comma,
}

/// One token with "preceded by space" flag.
#[derive(Clone, Debug)]
struct T {
    tok: Tok,
    space: bool,
}

enum Item {
    Text(String),
    Action(Vec<T>, usize),
}

fn is_space(c: u8) -> bool {
    matches!(c, b' ' | b'\t' | b'\r' | b'\n')
}

fn lex(src: &str) -> Result<Vec<Item>, String> {
    let b = src.as_bytes();
    let mut items = Vec::new();
    let mut i = 0;
    let mut text = String::new();
    let mut trim_next = false;
    let mut line = 1usize;
    while i < b.len() {
        if b[i] == b'{' && i + 1 < b.len() && b[i + 1] == b'{' {
            let mut j = i + 2;
            // left trim marker
            if j + 1 < b.len() && b[j] == b'-' && is_space(b[j + 1]) {
                let t = text.trim_end_matches([' ', '\t', '\r', '\n']).to_string();
                text = t;
                j += 1;
            }
            if trim_next {
                text = text.trim_start_matches([' ', '\t', '\r', '\n']).to_string();
            }
            if !text.is_empty() {
                items.push(Item::Text(std::mem::take(&mut text)));
            }
            // comment
            let mut k = j;
            while k < b.len() && is_space(b[k]) {
                k += 1;
            }
            if src[k..].starts_with("/*") {
                let end = src[k + 2..].find("*/").ok_or_else(|| format!("{line}: unclosed comment"))? + k + 2;
                let mut e = end + 2;
                let mut rt = false;
                let mut e2 = e;
                while e2 < b.len() && is_space(b[e2]) {
                    e2 += 1;
                }
                if src[e2..].starts_with("-}}") && e2 > e {
                    rt = true;
                    e = e2 + 1;
                } else if src[e2..].starts_with("}}") {
                    e = e2;
                } else {
                    return Err(format!("{line}: comment ends before closing delimiter"));
                }
                line += src[i..e].matches('\n').count();
                i = e + 2;
                trim_next = rt;
                continue;
            }
            let (toks, end, rt) = lex_action(src, j).map_err(|e| format!("{line}: {e}"))?;
            line += src[i..end].matches('\n').count();
            items.push(Item::Action(toks, line));
            i = end;
            trim_next = rt;
            continue;
        }
        let ch = src[i..].chars().next().unwrap();
        text.push(ch);
        i += ch.len_utf8();
    }
    if trim_next {
        text = text.trim_start_matches([' ', '\t', '\r', '\n']).to_string();
    }
    if !text.is_empty() {
        items.push(Item::Text(text));
    }
    Ok(items)
}

/// Lexes an action starting after `{{` (and its trim marker). Returns tokens, the index after `}}`, and
/// whether the right trim marker was present.
fn lex_action(src: &str, mut i: usize) -> Result<(Vec<T>, usize, bool), String> {
    let b = src.as_bytes();
    let mut toks: Vec<T> = Vec::new();
    loop {
        let mut space = false;
        while i < b.len() && is_space(b[i]) {
            i += 1;
            space = true;
        }
        if i >= b.len() {
            return Err("unclosed action".into());
        }
        if space && src[i..].starts_with("-}}") {
            return Ok((toks, i + 3, true));
        }
        if src[i..].starts_with("}}") {
            return Ok((toks, i + 2, false));
        }
        let c = b[i];
        let push = |toks: &mut Vec<T>, tok: Tok| toks.push(T { tok, space });
        match c {
            b'(' => {
                push(&mut toks, Tok::LParen);
                i += 1;
            }
            b')' => {
                push(&mut toks, Tok::RParen);
                i += 1;
            }
            b'|' => {
                push(&mut toks, Tok::Pipe);
                i += 1;
            }
            b',' => {
                push(&mut toks, Tok::Comma);
                i += 1;
            }
            b':' => {
                if i + 1 < b.len() && b[i + 1] == b'=' {
                    push(&mut toks, Tok::Declare);
                    i += 2;
                } else {
                    return Err("expected :=".into());
                }
            }
            b'=' => {
                push(&mut toks, Tok::Assign);
                i += 1;
            }
            b'"' => {
                let (s, n) = lex_quoted(&src[i..])?;
                push(&mut toks, Tok::Str(s));
                i += n;
            }
            b'`' => {
                let end = src[i + 1..].find('`').ok_or("unterminated raw quoted string")? + i + 1;
                push(&mut toks, Tok::Str(src[i + 1..end].to_string()));
                i = end + 1;
            }
            b'\'' => {
                let (s, n) = lex_char(&src[i..])?;
                push(&mut toks, Tok::Char(s));
                i += n;
            }
            b'$' => {
                let mut j = i + 1;
                while j < b.len() && (b[j].is_ascii_alphanumeric() || b[j] == b'_' || b[j] >= 0x80) {
                    j += 1;
                }
                push(&mut toks, Tok::Var(src[i..j].to_string()));
                i = j;
            }
            b'.' => {
                if i + 1 < b.len() && b[i + 1].is_ascii_digit() {
                    let j = lex_number_end(src, i);
                    push(&mut toks, Tok::Num(src[i..j].to_string()));
                    i = j;
                } else {
                    let mut j = i + 1;
                    while j < b.len() && (b[j].is_ascii_alphanumeric() || b[j] == b'_' || b[j] >= 0x80) {
                        j += 1;
                    }
                    if j == i + 1 {
                        push(&mut toks, Tok::Dot);
                    } else {
                        push(&mut toks, Tok::Field(src[i + 1..j].to_string()));
                    }
                    i = j;
                }
            }
            b'0'..=b'9' | b'-' | b'+' => {
                let j = lex_number_end(src, i);
                if j == i || (j == i + 1 && (c == b'-' || c == b'+')) {
                    return Err(format!("unexpected {:?} in command", c as char));
                }
                push(&mut toks, Tok::Num(src[i..j].to_string()));
                i = j;
            }
            _ if c.is_ascii_alphabetic() || c == b'_' || c >= 0x80 => {
                let mut j = i;
                while j < b.len() && (b[j].is_ascii_alphanumeric() || b[j] == b'_' || b[j] >= 0x80) {
                    j += 1;
                }
                push(&mut toks, Tok::Ident(src[i..j].to_string()));
                i = j;
            }
            _ => {
                let ch = src[i..].chars().next().unwrap();
                return Err(format!("unexpected {ch:?} in command"));
            }
        }
    }
}

fn lex_number_end(src: &str, i: usize) -> usize {
    let b = src.as_bytes();
    let mut j = i;
    if j < b.len() && (b[j] == b'-' || b[j] == b'+') {
        j += 1;
    }
    while j < b.len() {
        let c = b[j];
        if c.is_ascii_alphanumeric() || c == b'_' || c == b'.' {
            j += 1;
        } else if (c == b'-' || c == b'+')
            && j > i
            && matches!(b[j - 1], b'e' | b'E' | b'p' | b'P')
            && !src[i..j].starts_with("0x")
        {
            j += 1;
        } else {
            break;
        }
    }
    j
}

/// Lexes a Go double-quoted string; returns the value and the byte length consumed.
pub(crate) fn lex_quoted(s: &str) -> Result<(String, usize), String> {
    let mut out = String::new();
    let mut it = s.char_indices().skip(1).peekable();
    while let Some((i, c)) = it.next() {
        match c {
            '"' => return Ok((out, i + 1)),
            '\n' => return Err("unterminated quoted string".into()),
            '\\' => {
                let (_, e) = it.next().ok_or("unterminated quoted string")?;
                match e {
                    'n' => out.push('\n'),
                    't' => out.push('\t'),
                    'r' => out.push('\r'),
                    '\\' => out.push('\\'),
                    '"' => out.push('"'),
                    '\'' => out.push('\''),
                    'a' => out.push('\x07'),
                    'b' => out.push('\x08'),
                    'f' => out.push('\x0c'),
                    'v' => out.push('\x0b'),
                    '0'..='7' => {
                        let mut v = e.to_digit(8).unwrap();
                        for _ in 0..2 {
                            let (_, d) = it.next().ok_or("bad escape")?;
                            v = v * 8 + d.to_digit(8).ok_or("bad escape")?;
                        }
                        out.push(char::from_u32(v).ok_or("bad escape")?);
                    }
                    'x' | 'u' | 'U' => {
                        let n = match e {
                            'x' => 2,
                            'u' => 4,
                            _ => 8,
                        };
                        let mut v = 0u32;
                        for _ in 0..n {
                            let (_, d) = it.next().ok_or("bad escape")?;
                            v = v * 16 + d.to_digit(16).ok_or("bad escape")?;
                        }
                        out.push(char::from_u32(v).ok_or("bad escape")?);
                    }
                    _ => return Err("unknown escape sequence".into()),
                }
            }
            c => out.push(c),
        }
    }
    Err("unterminated quoted string".into())
}

fn lex_char(s: &str) -> Result<(char, usize), String> {
    // 'a' or '\n'
    let inner_end = s[1..].find('\'').ok_or("unterminated character constant")? + 1;
    let body = &s[1..inner_end];
    let q = format!("\"{body}\"");
    let (v, _) = lex_quoted(&q)?;
    let mut cs = v.chars();
    let c = cs.next().ok_or("empty character constant")?;
    if cs.next().is_some() {
        return Err("invalid character constant".into());
    }
    Ok((c, inner_end + 1))
}

fn parse_number(s: &str) -> Result<Arg, String> {
    let clean: String = s.chars().filter(|c| *c != '_').collect();
    let (neg, body) = match clean.strip_prefix('-') {
        Some(r) => (true, r.to_string()),
        None => (false, clean.trim_start_matches('+').to_string()),
    };
    let int = if let Some(h) = body.strip_prefix("0x").or_else(|| body.strip_prefix("0X")) {
        i64::from_str_radix(h, 16).ok()
    } else if let Some(o) = body.strip_prefix("0o").or_else(|| body.strip_prefix("0O")) {
        i64::from_str_radix(o, 8).ok()
    } else if let Some(bb) = body.strip_prefix("0b").or_else(|| body.strip_prefix("0B")) {
        i64::from_str_radix(bb, 2).ok()
    } else if body.len() > 1 && body.starts_with('0') && body.chars().all(|c| c.is_ascii_digit()) {
        i64::from_str_radix(&body[1..], 8).ok()
    } else {
        body.parse::<i64>().ok()
    };
    if let Some(i) = int {
        return Ok(Arg::Int(if neg { -i } else { i }));
    }
    match body.parse::<f64>() {
        Ok(f) => Ok(Arg::Float(if neg { -f } else { f })),
        Err(_) => Err(format!("bad number syntax: {s:?}")),
    }
}

struct Parser {
    items: Vec<Item>,
    pos: usize,
    range_depth: usize,
}

/// What ended a list.
enum End {
    Eof,
    End,
    Else(Vec<T>),
}

pub fn parse(src: &str) -> Result<Vec<Node>, String> {
    let items = lex(src)?;
    let mut p = Parser { items, pos: 0, range_depth: 0 };
    let (nodes, end) = p.list()?;
    match end {
        End::Eof => Ok(nodes),
        End::End => Err("unexpected {{end}}".into()),
        End::Else(_) => Err("unexpected {{else}}".into()),
    }
}

impl Parser {
    fn list(&mut self) -> Result<(Vec<Node>, End), String> {
        let mut nodes = Vec::new();
        while self.pos < self.items.len() {
            let idx = self.pos;
            self.pos += 1;
            let (toks, line) = match &self.items[idx] {
                Item::Text(t) => {
                    nodes.push(Node::Text(t.clone()));
                    continue;
                }
                Item::Action(t, l) => (t.clone(), *l),
            };
            let kw = match toks.first() {
                Some(T { tok: Tok::Ident(s), .. }) => s.clone(),
                None => return Err(format!("{line}: missing value for command")),
                _ => String::new(),
            };
            match kw.as_str() {
                "end" => {
                    if toks.len() > 1 {
                        return Err(format!("{line}: unexpected token in end"));
                    }
                    return Ok((nodes, End::End));
                }
                "else" => return Ok((nodes, End::Else(toks[1..].to_vec()))),
                "if" | "with" => {
                    let node = self.control(&kw, &toks[1..], line)?;
                    nodes.push(node);
                }
                "range" => {
                    let pipe = pipeline(&toks[1..], true).map_err(|e| format!("{line}: {e}"))?;
                    self.range_depth += 1;
                    let (list, end) = self.list()?;
                    let else_list = match end {
                        End::End => vec![],
                        End::Else(rest) => {
                            if !rest.is_empty() {
                                return Err(format!("{line}: unexpected tokens after else in range"));
                            }
                            let (l, e2) = self.list()?;
                            if !matches!(e2, End::End) {
                                return Err(format!("{line}: expected end"));
                            }
                            l
                        }
                        End::Eof => return Err(format!("{line}: unexpected EOF")),
                    };
                    self.range_depth -= 1;
                    nodes.push(Node::Range { pipe, list, else_list });
                }
                "break" | "continue" => {
                    if self.range_depth == 0 {
                        return Err(format!("{line}: {{{{{kw}}}}} outside {{{{range}}}}"));
                    }
                    nodes.push(if kw == "break" { Node::Break } else { Node::Continue });
                }
                "define" | "template" | "block" => {
                    return Err(format!("{line}: {{{{{kw}}}}} is not supported"));
                }
                _ => {
                    let pipe = pipeline(&toks, false).map_err(|e| format!("{line}: {e}"))?;
                    nodes.push(Node::Action(pipe));
                }
            }
        }
        Ok((nodes, End::Eof))
    }

    /// `if` / `with` with their `else`, `else if`, `else with` chains.
    fn control(&mut self, kw: &str, toks: &[T], line: usize) -> Result<Node, String> {
        let pipe = pipeline(toks, false).map_err(|e| format!("{line}: {e}"))?;
        let (list, end) = self.list()?;
        let else_list = match end {
            End::End => vec![],
            End::Eof => return Err(format!("{line}: unexpected EOF")),
            End::Else(rest) => {
                if rest.is_empty() {
                    let (l, e2) = self.list()?;
                    match e2 {
                        End::End => l,
                        _ => return Err(format!("{line}: expected end; found else or EOF")),
                    }
                } else {
                    let kw2 = match &rest[0].tok {
                        Tok::Ident(s) if s == "if" || s == "with" => s.clone(),
                        _ => return Err(format!("{line}: unexpected tokens after else")),
                    };
                    // `else if` shares the enclosing `end`.
                    vec![self.control(&kw2, &rest[1..], line)?]
                }
            }
        };
        Ok(if kw == "if" { Node::If { pipe, list, else_list } } else { Node::With { pipe, list, else_list } })
    }
}

/// Parses a pipeline from tokens (optionally with declarations).
fn pipeline(toks: &[T], range: bool) -> Result<Pipe, String> {
    let mut decls = Vec::new();
    let mut assign = false;
    let mut i = 0;
    // declarations: $x := / $x = / $i, $v :=
    let decl_end = toks.iter().position(|t| matches!(t.tok, Tok::Declare | Tok::Assign));
    if let Some(de) = decl_end {
        let all_vars = toks[..de].iter().enumerate().all(|(k, t)| {
            if k % 2 == 0 {
                matches!(t.tok, Tok::Var(_))
            } else {
                t.tok == Tok::Comma
            }
        });
        if de > 0 && all_vars && de % 2 == 1 {
            for t in toks[..de].iter().step_by(2) {
                if let Tok::Var(v) = &t.tok {
                    decls.push(v.clone());
                }
            }
            if decls.len() > 2 || (decls.len() == 2 && !range) {
                return Err("too many declarations".into());
            }
            assign = toks[de].tok == Tok::Assign;
            i = de + 1;
        }
    }
    let (cmds, used) = commands(&toks[i..])?;
    if i + used != toks.len() {
        return Err("unexpected \")\" in operand".into());
    }
    if cmds.is_empty() {
        return Err("missing value for command".into());
    }
    Ok(Pipe { decls, assign, cmds })
}

/// Parses commands separated by `|` until the end or a `)`. Returns the commands and tokens used.
fn commands(toks: &[T]) -> Result<(Vec<Cmd>, usize), String> {
    let mut cmds = Vec::new();
    let mut i = 0;
    let mut args = Vec::new();
    while i < toks.len() {
        match &toks[i].tok {
            Tok::RParen => break,
            Tok::Pipe => {
                if args.is_empty() {
                    return Err("missing command".into());
                }
                cmds.push(Cmd { args: std::mem::take(&mut args) });
                i += 1;
            }
            _ => {
                let (a, n) = operand(&toks[i..])?;
                args.push(a);
                i += n;
            }
        }
    }
    if !args.is_empty() {
        cmds.push(Cmd { args });
    } else if !cmds.is_empty() {
        return Err("missing command".into());
    }
    for c in &cmds {
        if c.args.len() > 1 {
            match &c.args[0] {
                Arg::Ident(_) | Arg::Field(_) | Arg::Chain(..) | Arg::Var(..) => {}
                other => return Err(format!("can't give argument to non-function {}", other.text())),
            }
        }
        if let Arg::Ident(name) = &c.args[0] {
            if !super::func_exists(name) {
                return Err(format!("function {:?} not defined", name));
            }
        }
        for a in c.args.iter().skip(1) {
            if let Arg::Ident(name) = a {
                if !super::func_exists(name) {
                    return Err(format!("function {:?} not defined", name));
                }
            }
        }
    }
    Ok((cmds, i))
}

/// One operand: a term plus directly attached `.Field`s.
fn operand(toks: &[T]) -> Result<(Arg, usize), String> {
    let (mut a, mut n) = term(toks)?;
    let mut extra = Vec::new();
    while n < toks.len() && !toks[n].space {
        if let Tok::Field(f) = &toks[n].tok {
            extra.push(f.clone());
            n += 1;
        } else {
            break;
        }
    }
    if !extra.is_empty() {
        a = match a {
            Arg::Field(mut f) => {
                f.extend(extra);
                Arg::Field(f)
            }
            Arg::Var(v, mut f) => {
                f.extend(extra);
                Arg::Var(v, f)
            }
            Arg::Dot => Arg::Field(extra),
            other => Arg::Chain(Box::new(other), extra),
        };
    }
    Ok((a, n))
}

fn term(toks: &[T]) -> Result<(Arg, usize), String> {
    let t = &toks[0];
    Ok(match &t.tok {
        Tok::Dot => (Arg::Dot, 1),
        Tok::Field(f) => (Arg::Field(vec![f.clone()]), 1),
        Tok::Var(v) => (Arg::Var(v.clone(), vec![]), 1),
        Tok::Str(s) => (Arg::Str(s.clone()), 1),
        Tok::Char(c) => (Arg::Int(*c as i64), 1),
        Tok::Num(s) => (parse_number(s)?, 1),
        Tok::Ident(s) => match s.as_str() {
            "true" => (Arg::Bool(true), 1),
            "false" => (Arg::Bool(false), 1),
            "nil" => (Arg::Nil, 1),
            "if" | "else" | "end" | "range" | "with" | "define" | "template" | "block" | "break" | "continue" => {
                return Err(format!("unexpected <{s}> in command"))
            }
            _ => (Arg::Ident(s.clone()), 1),
        },
        Tok::LParen => {
            let (cmds, used) = commands(&toks[1..])?;
            if 1 + used >= toks.len() || toks[1 + used].tok != Tok::RParen {
                return Err("unclosed left paren".into());
            }
            if cmds.is_empty() {
                return Err("missing value for parenthesized pipeline".into());
            }
            (Arg::Pipe(Box::new(Pipe { decls: vec![], assign: false, cmds })), used + 2)
        }
        other => return Err(format!("unexpected {other:?} in operand")),
    })
}
