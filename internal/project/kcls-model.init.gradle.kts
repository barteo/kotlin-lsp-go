// Gradle init script that writes a build's Kotlin/JVM modules as JSON for kcls, the language
// server on kc, without compiling anything:
//
//   ./gradlew -q --no-configuration-cache -I kcls-model.init.gradle.kts -Pkcls.out=model.json kclsModel
//
// Each KotlinCompile task (compileKotlin, compileTestKotlin, an Android module's
// compile<Variant>Kotlin, a multiplatform module's compileKotlinJvm) is a module: its sources, Java
// sources, class path, friend paths, module name, JDK, JVM target, explicit API mode, opt-ins and
// compiler plugins, as tools/gradle/use-kc.init.gradle.kts reads them to compile with kc, and the
// other projects it uses. What doesn't resolve without a build (a JVM module's jar an Android
// module's class path transforms) is left out and listed in errors; generated sources (view
// binding, Safe Args, BuildConfig, KSP) are those an earlier build left in their directories. With
// -Pkcls.sources=true (the default) the script also resolves the sources jars of each project's
// compile class paths, for navigation into libraries.
//
// The tasks' types are not on an init script's class path, so the script reads them through
// reflection, and depends on the Kotlin Gradle plugin's getters (checked with 2.4.20).
if (gradle.parent == null) {
  fun isKotlinCompile(task: Task) =
    task.javaClass.name.removeSuffix("_Decorated") == "org.jetbrains.kotlin.gradle.tasks.KotlinCompile"
  fun call(target: Any, name: String): Any? =
    target.javaClass.methods.first { it.name == name && it.parameterCount == 0 }.invoke(target)
  fun callPrefixed(target: Any, prefix: String): Any? =
    target.javaClass.methods.firstOrNull { it.name.startsWith(prefix) && it.parameterCount == 0 }
      ?.invoke(target)

  fun json(v: Any?): String = when (v) {
    null -> "null"
    is Boolean, is Number -> v.toString()
    is Map<*, *> -> v.entries.joinToString(",", "{", "}") { json(it.key.toString()) + ":" + json(it.value) }
    is Iterable<*> -> v.joinToString(",", "[", "]") { json(it) }
    else -> buildString {
      append('"')
      for (c in v.toString()) when {
        c == '"' -> append("\\\"")
        c == '\\' -> append("\\\\")
        c < ' ' -> append("\\u%04x".format(c.code))
        else -> append(c)
      }
      append('"')
    }
  }

  // group:artifact, for a jar in Gradle's cache (files-2.1/group/artifact/version/hash/jar).
  fun coordinates(jar: File): String {
    val parts = jar.path.split(File.separatorChar)
    val i = parts.indexOf("files-2.1")
    return if (i >= 0 && parts.size > i + 2) "${parts[i + 1]}:${parts[i + 2]}" else jar.nameWithoutExtension
  }
  val knownPlugins = mapOf(
    "compose-compiler-plugin" to "compose",
    "serialization-compiler-plugin" to "serialization",
    "parcelize-compiler" to "parcelize",
    "dev.zacsweers.metro:compiler" to "metro",
  )
  val registrars = listOf("CompilerPluginRegistrar", "ComponentRegistrar")
    .map { "META-INF/services/org.jetbrains.kotlin.compiler.plugin.$it" }

  // The message of the innermost cause of a failure, which names what is missing.
  fun rootMessage(e: Throwable): String {
    var c = e
    while (c.cause != null && c.cause !== c) c = c.cause!!
    return (c.message ?: c.javaClass.name).lineSequence().first().take(300)
  }

  // The directories of an Android variant's sources, as AGP's IDE model reads them: the entries
  // of the list a mapped provider o is made from, each a DirectoryEntry that gives its directory
  // without querying the task that generates it (asFileTreeWithoutTaskDependency). Null if o is
  // not such a provider.
  fun directoryEntries(project: Project, o: Any): List<File>? {
    if (o !is org.gradle.api.provider.Provider<*>) return null
    var c: Class<*>? = o.javaClass
    var from: Any? = null
    while (c != null && from == null) {
      from = runCatching { c.getDeclaredField("provider").apply { isAccessible = true }.get(o) }.getOrNull()
      c = c.superclass
    }
    val entries = runCatching { (from as org.gradle.api.provider.Provider<*>).get() as List<*> }.getOrNull()
    if (entries.isNullOrEmpty()) return null
    val creator: () -> Any = { project.objects.fileTree() }
    return runCatching {
      entries.flatMap { e ->
        val trees = e!!.javaClass.methods
          .first { it.name == "asFileTreeWithoutTaskDependency" && it.parameterCount == 1 }
          .invoke(e, creator) as Iterable<*>
        trees.flatMap { (it as org.gradle.api.file.FileTree).files }
      }
    }.getOrNull()
  }

  // The files of o, a file collection or anything Project.files takes, as far as they resolve:
  // the parts that fail are left out and added to failed. Nothing is built, so a part fails when
  // it needs an output that is not there yet: an Android module's class path transforms the jar
  // of a JVM module it uses, which must exist, and a generated source directory can't be queried
  // before the task that generates it has run. The parts of a file collection are tried one by
  // one, and an Android variant's source directories are read as AGP's IDE model reads them, so
  // that the files generated by an earlier build (view binding, Safe Args, BuildConfig, KSP) are
  // found.
  fun resolve(project: Project, o: Any?, tree: Boolean, failed: MutableList<Throwable>, depth: Int = 0): List<File> {
    if (o == null) return emptyList()
    val all = runCatching { project.files(o).let { if (tree) it.asFileTree.files else it.files } }
    all.getOrNull()?.let { return it.toList() }
    if (tree) directoryEntries(project, o)?.let { return it }
    // Sources only: a union's collections, and the collection a filtered tree or a file
    // collection's tree is of. A source collection's filter keeps the .kt and .java files, which
    // the model keeps too.
    fun wrapped(): List<Any>? = if (!tree || depth >= 8) null else
      runCatching { (call(o, "getSources") as Iterable<*>).filterNotNull() }.getOrNull()
        ?: runCatching { listOfNotNull(callPrefixed(o, "getTree") ?: callPrefixed(o, "getCollection")) }
          .getOrNull()?.takeIf { it.isNotEmpty() }
    val parts: Iterable<Any?> = when (o) {
      is org.gradle.api.file.ConfigurableFileCollection -> o.from
      is Collection<*> -> o
      is Array<*> -> o.asList()
      else -> wrapped() ?: run {
        failed += all.exceptionOrNull()!!
        return emptyList()
      }
    }
    return parts.flatMap { resolve(project, it, tree, failed, depth + 1) }
  }

  // The configuration a compile task's class path comes from: compileClasspath for main,
  // <sourceSet>CompileClasspath for the others, as testCompileClasspath or
  // demoDebugCompileClasspath.
  fun classPathConfiguration(task: Task): org.gradle.api.artifacts.Configuration? {
    var set = task.name.removePrefix("compile")
    set = if (set.endsWith("Kotlin")) set.removeSuffix("Kotlin") else set.replaceFirst("Kotlin", "")
    val name = if (set.isEmpty()) "compileClasspath" else set.replaceFirstChar { it.lowercase() } + "CompileClasspath"
    return task.project.configurations.findByName(name)?.takeIf { it.isCanBeResolved }
  }

  // leftOut maps "<project>: sources" and "<project>: class path" to what failed to resolve.
  fun module(task: Task, leftOut: MutableMap<String, MutableSet<String>>): Map<String, Any?> {
    val project = task.project
    val m = linkedMapOf<String, Any?>(
      "project" to project.path, "projectDir" to project.projectDir.path, "task" to task.name,
    )
    fun report(what: String, failed: List<Throwable>) =
      failed.forEach { leftOut.getOrPut("${project.path}: $what") { linkedSetOf() } += rootMessage(it) }
    fun option(name: String) = runCatching {
      (call(call(task, "getCompilerOptions")!!, name) as org.gradle.api.provider.Provider<*>).orNull
    }.getOrNull()

    // getSources filters getSourceFiles, whose parts are tried one by one if it fails as a whole.
    val sourcesFailed = mutableListOf<Throwable>()
    val kotlinSources = runCatching {
      (call(task, "getSources") as org.gradle.api.file.FileCollection).asFileTree.files.toList()
    }.getOrElse { e ->
      val parts = runCatching { callPrefixed(task, "getSourceFiles") }.getOrNull()
      if (parts != null) resolve(project, parts, true, sourcesFailed) else emptyList<File>().also { sourcesFailed += e }
    }
    val javaSources = resolve(project, runCatching { call(task, "getJavaSources") }.getOrNull(), true, sourcesFailed)
    report("sources", sourcesFailed)
    m["sources"] = (kotlinSources + javaSources)
      .filter { it.name.endsWith(".kt") || it.name.endsWith(".java") }
      .map { it.path }.distinct().sorted()

    // The other projects on the class path, which kcls links by their sources, whether or not
    // their jars resolve. Resolving the dependency graph needs no files.
    val configuration = classPathConfiguration(task)
    m["projectDependencies"] = runCatching {
      val result = configuration!!.incoming.resolutionResult
      result.allComponents.map { it.id }
        .filter { it != result.root.id }
        .filterIsInstance<org.gradle.api.artifacts.component.ProjectComponentIdentifier>()
        .map { it.projectPath }.distinct()
    }.getOrDefault(emptyList())

    val classPathFailed = mutableListOf<Throwable>()
    var classPath = resolve(project, runCatching { call(task, "getLibraries") }.getOrNull(), false, classPathFailed)
    if (classPathFailed.isNotEmpty() && configuration != null) {
      // The configuration's artifacts fail together if one does: take those that resolve. An
      // Android module compiles against their android-classes-jar form, as AGP asks for it.
      val android = project.extensions.findByName("android") != null
      runCatching {
        val view = configuration.incoming.artifactView {
          lenient(true)
          if (android) attributes {
            attribute(org.gradle.api.attributes.Attribute.of("artifactType", String::class.java), "android-classes-jar")
          }
        }.artifacts
        classPath = classPath + view.artifactFiles.files
        classPathFailed.clear()
        classPathFailed += view.failures
      }
    }
    report("class path", classPathFailed)
    m["classPath"] = classPath.map { it.path }.distinct()
    m["friendPaths"] = runCatching {
      (call(task, "getFriendPaths") as org.gradle.api.file.FileCollection).files.map { it.path }
    }.getOrDefault(emptyList())
    m["output"] = runCatching {
      (call(task, "getDestinationDirectory") as org.gradle.api.file.DirectoryProperty).get().asFile.path
    }.getOrNull()
    m["moduleName"] = option("getModuleName") as String?
    m["noJdk"] = option("getNoJdk") == true
    m["jdkHome"] = runCatching {
      val toolchain = call(task, "getKotlinJavaToolchain")!!
      val java = callPrefixed(toolchain, "getJavaExecutable") as org.gradle.api.file.RegularFileProperty
      java.get().asFile.canonicalFile.parentFile.parentFile.path
    }.getOrNull()
    m["jvmTarget"] = runCatching { option("getJvmTarget")?.let { call(it, "getTarget") as String } }.getOrNull()
    val freeArgs = (option("getFreeCompilerArgs") as List<*>?).orEmpty().filterIsInstance<String>()
    m["explicitApi"] = freeArgs.lastOrNull { it.startsWith("-Xexplicit-api=") }?.substringAfter('=')
      ?: runCatching {
        val mode = (callPrefixed(task, "getExplicitApiMode") as org.gradle.api.provider.Provider<*>?)?.orNull
        mode?.toString()?.lowercase()?.takeIf { it == "strict" || it == "warning" }
      }.getOrNull()
    m["multiPlatform"] = "-Xmulti-platform" in freeArgs || runCatching {
      (callPrefixed(task, "getMultiPlatformEnabled") as org.gradle.api.provider.Provider<*>?)?.orNull == true
    }.getOrDefault(false)
    m["optIns"] = ((option("getOptIn") as List<*>?).orEmpty().filterIsInstance<String>() +
      freeArgs.filter { it.startsWith("-opt-in=") }.map { it.substringAfter('=') }).distinct()
    m["plugins"] = runCatching {
      (call(task, "getPluginClasspath") as org.gradle.api.file.FileCollection).files
        .filter { f ->
          f.isFile && runCatching {
            java.util.zip.ZipFile(f).use { z -> registrars.any { z.getEntry(it) != null } }
          }.getOrDefault(false)
        }
        .map { coordinates(it) }
        .map { c -> knownPlugins.entries.firstOrNull { c.contains(it.key) }?.value ?: c }
        .distinct()
    }.getOrDefault(emptyList())
    return m
  }

  // The sources jars of the jars on a project's compile class paths, from the repositories.
  fun sourceJars(project: Project, into: MutableMap<String, String>) {
    val configurations = project.configurations.filter {
      it.isCanBeResolved && it.name.endsWith("ompileClasspath")
    }
    for (configuration in configurations) runCatching {
      val artifacts = configuration.incoming.artifactView { lenient(true) }.artifacts.artifacts
      val byComponent = artifacts
        .filter { it.id.componentIdentifier is org.gradle.api.artifacts.component.ModuleComponentIdentifier }
        .groupBy { it.id.componentIdentifier }
      if (byComponent.isEmpty()) return@runCatching
      val result = project.dependencies.createArtifactResolutionQuery()
        .forComponents(byComponent.keys)
        .withArtifacts(org.gradle.jvm.JvmLibrary::class.java, org.gradle.language.base.artifact.SourcesArtifact::class.java)
        .execute()
      for (component in result.resolvedComponents) {
        val sources = component.getArtifacts(org.gradle.language.base.artifact.SourcesArtifact::class.java)
          .filterIsInstance<org.gradle.api.artifacts.result.ResolvedArtifactResult>()
          .firstOrNull()?.file ?: continue
        for (binary in byComponent[component.id].orEmpty()) into[binary.file.path] = sources.path
      }
    }
  }

  rootProject {
    tasks.register("kclsModel") {
      description = "Writes the Kotlin modules of the build as JSON for kcls, to the file -Dkcls.out names."
    }
  }
  gradle.taskGraph.whenReady {
    if (allTasks.none { it.name == "kclsModel" && it.project == it.project.rootProject }) return@whenReady
    fun property(name: String) = System.getProperty(name) ?: gradle.startParameter.projectProperties[name]
    val out = property("kcls.out") ?: throw GradleException("kclsModel: no -Dkcls.out or -Pkcls.out")
    val modules = mutableListOf<Map<String, Any?>>()
    val errors = mutableListOf<String>()
    val leftOut = linkedMapOf<String, MutableSet<String>>()
    val jars = sortedMapOf<String, String>()
    for (project in rootProject.allprojects) {
      val compiles = runCatching { project.tasks.matching { isKotlinCompile(it) }.toList() }
        .onFailure { errors += "${project.path}: ${it.message}" }
        .getOrDefault(emptyList())
      for (task in compiles) {
        runCatching { modules += module(task, leftOut) }.onFailure { errors += "${task.path}: ${it.message}" }
      }
      if (compiles.isNotEmpty() && property("kcls.sources") != "false") sourceJars(project, jars)
    }
    // A project's variants fail alike: name two failures of each project.
    for ((what, failures) in leftOut) {
      val more = if (failures.size > 2) " (and ${failures.size - 2} more)" else ""
      errors += "$what: left out ${failures.take(2).joinToString("; ")}$more"
    }
    File(out).writeText(json(mapOf(
      "gradleVersion" to gradle.gradleVersion,
      "modules" to modules,
      "sourceJars" to jars,
      "errors" to errors,
    )))
  }
}
